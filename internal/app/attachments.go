package app

import (
	"bytes"
	"context"
	"database/sql"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"com-itemgather/internal/filelock"
	"com-itemgather/internal/security"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

func (a *App) uploadAttachment(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, a.cfg.MaxUploadBytes+1024*1024)
	if err := r.ParseMultipartForm(1024 * 1024); err != nil {
		writeError(w, fail(413, "upload_too_large", "图片超过大小限制或表单无效"))
		return
	}
	defer r.MultipartForm.RemoveAll()
	ideaID := r.FormValue("idea_id")
	productID := r.FormValue("product_id")
	companyID := r.FormValue("company_id")
	kind, parentID := "", ""
	for k, id := range map[string]string{"idea": ideaID, "product": productID, "company": companyID} {
		if id != "" {
			if parentID != "" {
				writeError(w, fail(422, "validation", "必须且只能指定一条记录"))
				return
			}
			kind, parentID = k, id
		}
	}
	if parentID == "" {
		writeError(w, fail(422, "validation", "请选择要添加附件的记录"))
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, fail(422, "validation", "请选择要上传的图片"))
		return
	}
	defer file.Close()
	attachment, created, err := a.storeAttachment(r.Context(), currentUser(r).ID, attachmentUpload{
		Kind: kind, ParentID: parentID, ClientID: r.FormValue("client_id"), ReplaceID: r.FormValue("replace_id"), Filename: header.Filename, Body: file,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, attachment)
}

type attachmentUpload struct {
	Kind, ParentID, ClientID, ReplaceID, Filename string
	Body                                          io.Reader
}

func (a *App) storeAttachment(ctx context.Context, uploader string, upload attachmentUpload) (Attachment, bool, error) {
	kind, parentID := upload.Kind, upload.ParentID
	table := map[string]string{"company": "companies", "idea": "ideas", "product": "products"}[kind]
	if table == "" || parentID == "" {
		return Attachment{}, false, fail(422, "validation", "请选择要添加附件的记录")
	}
	var ideaID, productID, companyID string
	switch kind {
	case "idea":
		ideaID = parentID
	case "company":
		companyID = parentID
	case "product":
		productID = parentID
	}
	maxBytes := a.cfg.MaxUploadBytes
	if kind == "company" && maxBytes > 3*1024*1024 {
		maxBytes = 3 * 1024 * 1024
	}
	unlock, err := a.lockAttachments(ctx)
	if err != nil {
		return Attachment{}, false, err
	}
	defer unlock()
	checkParent := func(q querier) error {
		var exists int
		if e := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE id=? AND deleted_at IS NULL", parentID).Scan(&exists); e != nil {
			return e
		}
		if exists != 1 {
			return fail(404, "not_found", "要添加附件的记录不存在")
		}
		return nil
	}
	if err = checkParent(a.db); err != nil {
		return Attachment{}, false, err
	}
	clientID := strings.TrimSpace(upload.ClientID)
	if len(clientID) > 100 {
		return Attachment{}, false, fail(422, "validation", "附件提交标识过长")
	}
	if clientID != "" {
		var existing Attachment
		var thumbnail bool
		err := a.db.QueryRowContext(ctx, `SELECT id,COALESCE(idea_id,''),COALESCE(product_id,''),COALESCE(company_id,''),original_name,mime_type,size,thumbnail_path IS NOT NULL,created_at FROM attachments WHERE uploader_id=? AND client_id=?`, uploader, clientID).Scan(&existing.ID, &existing.IdeaID, &existing.ProductID, &existing.CompanyID, &existing.OriginalName, &existing.MimeType, &existing.Size, &thumbnail, &existing.CreatedAt)
		if err == nil {
			if existing.IdeaID != ideaID || existing.ProductID != productID || existing.CompanyID != companyID {
				return Attachment{}, false, fail(409, "idempotency_conflict", "附件提交标识已用于另一条记录")
			}
			existing.URL = "/api/attachments/" + existing.ID
			if thumbnail {
				existing.ThumbnailURL = existing.URL + "?thumbnail=1"
			}
			return existing, false, nil
		}
		if err != sql.ErrNoRows {
			return Attachment{}, false, err
		}
	}
	var count int
	if err = a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM attachments WHERE "+kind+"_id=?", parentID).Scan(&count); err != nil {
		return Attachment{}, false, err
	}
	if kind != "company" && count >= a.cfg.MaxAttachments {
		return Attachment{}, false, fail(422, "attachment_limit", "附件数量已达到上限")
	}
	var oldLogoID string
	var oldLogoSize int64
	oldPaths := []string{}
	if kind == "company" {
		if err = a.db.QueryRowContext(ctx, "SELECT id,size FROM attachments WHERE company_id=?", parentID).Scan(&oldLogoID, &oldLogoSize); err != nil && err != sql.ErrNoRows {
			return Attachment{}, false, err
		}
		if oldLogoID != upload.ReplaceID {
			return Attachment{}, false, fail(409, "logo_changed", "公司 Logo 已变化，请刷新后再更换")
		}
		oldPaths = a.attachmentPaths(ctx, a.db, "company", parentID)
	}
	var used int64
	if err = a.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(size),0) FROM attachments").Scan(&used); err != nil {
		return Attachment{}, false, err
	}
	data, err := io.ReadAll(io.LimitReader(upload.Body, maxBytes+1))
	if err != nil {
		return Attachment{}, false, err
	}
	if int64(len(data)) > maxBytes {
		return Attachment{}, false, fail(413, "upload_too_large", "图片超过大小限制")
	}
	if len(data) == 0 || used-oldLogoSize+int64(len(data)) > a.cfg.MaxStorageBytes {
		return Attachment{}, false, fail(413, "storage_limit", "存储空间不足或文件为空")
	}
	mimeType := http.DetectContentType(data)
	extension := ""
	switch mimeType {
	case "image/jpeg":
		extension = ".jpg"
	case "image/png":
		extension = ".png"
	case "image/webp":
		extension = ".webp"
	default:
		return Attachment{}, false, fail(415, "unsupported_image", "只支持 JPEG、PNG 和 WebP 图片")
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width < 1 || config.Height < 1 || config.Width > 30000 || config.Height > 30000 || int64(config.Width)*int64(config.Height) > 40000000 {
		return Attachment{}, false, fail(415, "invalid_image", "图片内容损坏或尺寸无效")
	}
	if err = os.MkdirAll(a.cfg.AttachmentDir, 0o700); err != nil {
		return Attachment{}, false, err
	}
	id := security.ID()
	filename := id + extension
	path := filepath.Join(a.cfg.AttachmentDir, filename)
	temporary := filepath.Join(a.cfg.AttachmentDir, "."+id+".tmp")
	if err = os.WriteFile(temporary, data, 0o600); err != nil {
		return Attachment{}, false, err
	}
	if err = os.Rename(temporary, path); err != nil {
		os.Remove(temporary)
		return Attachment{}, false, err
	}
	thumbnailPath, thumbErr := makeThumbnail(data, a.cfg.AttachmentDir, id)
	if thumbErr != nil {
		removeFiles([]string{path, thumbnailPath})
		return Attachment{}, false, fail(415, "invalid_image", "图片内容损坏，无法读取")
	}
	thumbnail := filepath.Base(thumbnailPath)
	timestamp := now()
	originalName := clean(filepath.Base(upload.Filename), 200)
	if originalName == "" {
		originalName = "image" + extension
	}
	var ideaValue, productValue, companyValue any
	if ideaID != "" {
		ideaValue = ideaID
	} else if productID != "" {
		productValue = productID
	} else {
		companyValue = companyID
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		removeFiles([]string{path, thumbnailPath})
		return Attachment{}, false, err
	}
	defer tx.Rollback()
	if err = checkParent(tx); err == nil && oldLogoID != "" {
		_, err = tx.ExecContext(ctx, "DELETE FROM attachments WHERE id=?", oldLogoID)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, "INSERT INTO attachments(id,client_id,idea_id,product_id,company_id,uploader_id,original_name,mime_type,size,file_path,thumbnail_path,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)", id, nullString(clientID), ideaValue, productValue, companyValue, uploader, originalName, mimeType, len(data), filename, nullString(thumbnail), timestamp)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		removeFiles([]string{path, thumbnailPath})
		return Attachment{}, false, err
	}
	removeFiles(oldPaths)
	a.emit("attachment.changed", "attachment", "")
	attachment := Attachment{ID: id, IdeaID: ideaID, ProductID: productID, CompanyID: companyID, OriginalName: originalName, MimeType: mimeType, Size: int64(len(data)), URL: "/api/attachments/" + id, CreatedAt: timestamp}
	if thumbnail != "" {
		attachment.ThumbnailURL = attachment.URL + "?thumbnail=1"
	}
	return attachment, true, nil
}

func makeThumbnail(data []byte, directory, id string) (string, error) {
	source, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	scale := 1.0
	if width > 480 || height > 480 {
		scaleX := float64(480) / float64(width)
		scaleY := float64(480) / float64(height)
		scale = scaleX
		if scaleY < scale {
			scale = scaleY
		}
	}
	target := image.NewRGBA(image.Rect(0, 0, max(1, int(float64(width)*scale)), max(1, int(float64(height)*scale))))
	draw.CatmullRom.Scale(target, target.Bounds(), source, bounds, draw.Over, nil)
	path := filepath.Join(directory, id+".thumb.jpg")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if err = jpeg.Encode(file, target, &jpeg.Options{Quality: 82}); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		os.Remove(path)
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	return path, nil
}

func (a *App) downloadAttachment(w http.ResponseWriter, r *http.Request) {
	var id, name, mimeType, path string
	var thumbnail sql.NullString
	err := a.db.QueryRowContext(r.Context(), "SELECT id,original_name,mime_type,file_path,thumbnail_path FROM attachments WHERE id=?", r.PathValue("id")).Scan(&id, &name, &mimeType, &path, &thumbnail)
	if err != nil {
		writeError(w, ensureNoRows(err))
		return
	}
	if r.URL.Query().Get("thumbnail") == "1" && thumbnail.Valid {
		path = thumbnail.String
		mimeType = "image/jpeg"
	}
	if filepath.Base(path) != path {
		writeError(w, fail(500, "invalid_path", "附件路径无效"))
		return
	}
	fullPath := filepath.Join(a.cfg.AttachmentDir, path)
	file, err := os.Open(fullPath)
	if err != nil {
		writeError(w, fail(404, "not_found", "附件文件不存在"))
		return
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": name}))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	http.ServeContent(w, r, name, stat.ModTime(), file)
}
func (a *App) deleteAttachment(w http.ResponseWriter, r *http.Request) {
	unlock, err := a.lockAttachments(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	defer unlock()
	var path string
	var thumbnail sql.NullString
	err = a.db.QueryRowContext(r.Context(), "SELECT file_path,thumbnail_path FROM attachments WHERE id=?", r.PathValue("id")).Scan(&path, &thumbnail)
	if err != nil {
		writeError(w, ensureNoRows(err))
		return
	}
	result, err := a.db.ExecContext(r.Context(), "DELETE FROM attachments WHERE id=?", r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	count, _ := result.RowsAffected()
	if count != 1 {
		writeError(w, fail(404, "not_found", "附件不存在"))
		return
	}
	paths := []string{filepath.Join(a.cfg.AttachmentDir, path)}
	if thumbnail.Valid {
		paths = append(paths, filepath.Join(a.cfg.AttachmentDir, thumbnail.String))
	}
	removeFiles(paths)
	a.emit("attachment.changed", "attachment", "")
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *App) lockAttachments(ctx context.Context) (func(), error) {
	return filelock.Acquire(ctx, a.cfg.AttachmentDir+".lock")
}

func loadAttachments(ctx context.Context, q querier, kind, id string, limit int) ([]Attachment, error) {
	column := "idea_id"
	if kind == "product" {
		column = "product_id"
	} else if kind == "company" {
		column = "company_id"
	}
	rows, err := q.QueryContext(ctx, "SELECT id,COALESCE(idea_id,''),COALESCE(product_id,''),COALESCE(company_id,''),original_name,mime_type,size,thumbnail_path IS NOT NULL,created_at FROM attachments WHERE "+column+"=? ORDER BY created_at,id LIMIT ?", id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Attachment{}
	for rows.Next() {
		var item Attachment
		var thumbnail bool
		if err := rows.Scan(&item.ID, &item.IdeaID, &item.ProductID, &item.CompanyID, &item.OriginalName, &item.MimeType, &item.Size, &thumbnail, &item.CreatedAt); err != nil {
			return nil, err
		}
		item.URL = "/api/attachments/" + item.ID
		if thumbnail {
			item.ThumbnailURL = item.URL + "?thumbnail=1"
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
func (a *App) attachmentPaths(ctx context.Context, q querier, kind, id string) []string {
	rows, err := q.QueryContext(ctx, "SELECT file_path,COALESCE(thumbnail_path,'') FROM attachments WHERE "+kind+"_id=?", id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	paths := []string{}
	for rows.Next() {
		var path, thumbnail string
		rows.Scan(&path, &thumbnail)
		if filepath.Base(path) == path {
			paths = append(paths, filepath.Join(a.cfg.AttachmentDir, path))
		}
		if thumbnail != "" && filepath.Base(thumbnail) == thumbnail {
			paths = append(paths, filepath.Join(a.cfg.AttachmentDir, thumbnail))
		}
	}
	return paths
}
func removeFiles(paths []string) {
	for _, path := range paths {
		if path != "" {
			_ = os.Remove(path)
		}
	}
}
func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
