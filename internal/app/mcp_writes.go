package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (a *App) mcpBase64Limit() int64 {
	return 4 * ((a.cfg.MaxUploadBytes + 2) / 3)
}

// This allowlist is independent of the web payloads. New web actions or
// fields must never become MCP tools implicitly.
func mcpEditableFields(kind string, variant bool) []string {
	switch kind {
	case "product", "tool", "other":
		if variant {
			return []string{"variant_name", "variant_description", "development_status", "attributes"}
		}
		fields := []string{"chinese_name", "english_name", "category", "description", "development_status", "attributes"}
		if kind != "other" {
			fields = append(fields, "company_id")
		}
		if kind == "tool" {
			fields = append(fields, "use_category")
		}
		return fields
	case "idea":
		return []string{"display_title", "content", "summary", "notes", "idea_types", "product_directions"}
	case "company":
		return []string{"chinese_name", "english_name", "aliases", "description"}
	case "recipe":
		return []string{"name", "notes", "verification", "development_status", "output_quantity"}
	}
	return nil
}

func (a *App) addMCPWrites(server *mcp.Server, output any) {
	text := func(limit int) map[string]any { return map[string]any{"type": "string", "maxLength": limit} }
	id := text(200)
	id["description"] = "Exact kind:id from fetch. Existing, active records only."
	version := map[string]any{"type": "integer", "minimum": 1, "description": "record.version from your latest fetch. On conflict fetch again and review before retrying."}
	attr := mcpObjectSchema(map[string]any{
		"key":   map[string]any{"type": "string", "minLength": 1, "maxLength": 80},
		"value": text(2000), "certainty": map[string]any{"type": "string", "enum": []string{"asserted", "tentative", "undecided"}},
	}, "key", "value", "certainty")
	tags := map[string]any{"type": "array", "maxItems": 30, "items": text(80)}
	fields := map[string]any{
		"chinese_name": text(160), "english_name": text(160), "description": text(100000), "category": text(100),
		"company_id": text(100), "development_status": text(100), "use_category": text(80),
		"variant_name": text(160), "variant_description": text(100000),
		"attributes": map[string]any{"type": "array", "items": attr, "maxItems": 100, "description": "Complete replacement list. Preserve any attributes you want to keep."},
		"aliases":    text(2000), "display_title": text(160), "summary": text(4000), "content": text(200000),
		"idea_types": tags, "product_directions": tags, "name": text(160), "notes": text(100000),
		"verification":    map[string]any{"type": "string", "enum": []string{"untested", "verified", "invalid"}},
		"output_quantity": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000000000},
	}
	changes := map[string]any{"type": "object", "properties": fields, "minProperties": 1, "additionalProperties": false}
	add := func(name, title, desc string, input map[string]any, replace bool, run func(context.Context, User, map[string]any) (string, error)) {
		open := false
		mcp.AddTool(server, &mcp.Tool{Name: name, Title: title, Description: desc,
			InputSchema: input, OutputSchema: output,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &replace, OpenWorldHint: &open, IdempotentHint: !replace},
			Meta:        mcp.Meta{"securitySchemes": []map[string]any{{"type": "oauth2", "scopes": []string{mcpReadScope, mcpWriteScope}}}},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
			failed := func(msg string) (*mcp.CallToolResult, any, error) {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil, nil
			}
			actor, ok := ctx.Value(userKey).(User)
			if !ok || actor.ID == "" || mcpScope(ctx) != mcpEditScope {
				return failed("需要重新连接并授权编辑创意库")
			}
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			key, err := run(ctx, actor, args)
			if err != nil {
				var api *APIError
				if errors.As(err, &api) && api.Status < 500 {
					if api.Code == "version_conflict" {
						return failed("版本冲突，请重新 fetch 核对最新内容后再提交")
					}
					return failed(api.Message)
				}
				a.log.Printf("MCP %s: %v", name, err)
				return failed("无法确认保存结果，请先用 fetch 核对")
			}
			// Never return web response objects or conflict details (account IDs).
			result, err := a.mcpFetch(ctx, key)
			if err != nil {
				return failed("已保存但无法回读，请用 fetch 核对")
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: encodeJSON(result)}}}, result, nil
		})
	}
	add("update_record", "编辑创意库记录",
		"Fetch first. Patch only explicitly requested fields on one existing record. For items use chinese_name/english_name, description, category, development_status or attributes; parent fields sync to all variants. For a variant use variant_name, variant_description, development_status or attributes. Ideas use display_title/content/summary/notes/idea_types/product_directions; companies use names/aliases/description; recipes use name, notes, output_quantity, verification or development_status. Arrays replace the entire field. No deletion. Returns a fresh fetch.",
		mcpObjectSchema(map[string]any{"id": id, "version": version, "changes": changes}, "id", "version", "changes"), true, a.mcpUpdate)
	add("upload_image", "追加创意库图片",
		"Append a JPEG, PNG or WebP to an existing product, variant, tool, other item, idea or company without a logo. Use standard Base64 only, no URL or path. Identical retries by the same user return the same attachment. Returns a fresh fetch with attachment metadata.",
		mcpObjectSchema(map[string]any{"id": id, "filename": text(200),
			"image_base64": map[string]any{"type": "string", "minLength": 4, "maxLength": a.mcpBase64Limit(),
				"description": fmt.Sprintf("Raw standard Base64 with padding. At most %d bytes decoded; company logos at most 3 MiB.", a.cfg.MaxUploadBytes)}}, "id", "filename", "image_base64"), false, a.mcpUpload)
}

func (a *App) mcpUpdate(ctx context.Context, actor User, args map[string]any) (string, error) {
	var in struct {
		ID      string         `json:"id"`
		Version int            `json:"version"`
		Changes map[string]any `json:"changes"`
	}
	if err := decodeMCPArguments(json.RawMessage(encodeJSON(args)), &in); err != nil {
		return "", err
	}
	kind, id, err := parseMCPRecordID(in.ID)
	if err != nil {
		return "", err
	}
	live, err := a.mcpFetch(ctx, in.ID)
	if err != nil {
		return "", err
	}
	record := live["record"].(map[string]any)
	if record["version"] != in.Version {
		return "", fail(409, "version_conflict", "记录已改变")
	}
	parent, _ := record["parent_product_id"].(string)
	allowed := mcpEditableFields(kind, parent != "")
	if len(in.Changes) == 0 {
		return "", fail(422, "validation", "请指定要修改的字段")
	}
	for k, v := range in.Changes {
		if v == nil || !slices.Contains(allowed, k) {
			return "", fail(422, "validation", "该记录只允许修改 "+strings.Join(allowed, "、"))
		}
		if s, ok := v.(string); ok && strings.TrimSpace(s) == "" && (k == "chinese_name" || k == "english_name" || k == "variant_name" || k == "display_title" || k == "name" || k == "content") {
			return "", fail(422, "validation", "标题、名称或正文不能改为空白")
		}
	}
	raw := json.RawMessage(encodeJSON(in.Changes))
	switch kind {
	case "product", "tool", "other":
		body := productPatch{Version: in.Version}
		if err = decodeMCPArguments(raw, &body); err != nil {
			return "", err
		}
		if body.Attributes != nil {
			for _, attr := range *body.Attributes {
				if strings.TrimSpace(attr.Key) == "" {
					return "", fail(422, "validation", "属性名不能为空")
				}
			}
		}
		_, err = a.patchProduct(ctx, id, actor, body)
	case "idea":
		body := ideaPatch{Version: in.Version}
		if err = decodeMCPArguments(raw, &body); err != nil {
			return "", err
		}
		if body.Notes != nil && len([]rune(*body.Notes)) > 20000 {
			return "", fail(422, "validation", "灵感备注过长")
		}
		_, err = a.patchIdea(ctx, id, actor, body)
	case "company":
		body := companyInput{Version: in.Version, ChineseName: record["chinese_name"].(string), EnglishName: record["english_name"].(string), Aliases: record["aliases"].(string), Description: record["description"].(string)}
		if err = decodeMCPArguments(raw, &body); err != nil {
			return "", err
		}
		_, err = a.persistCompany(ctx, id, actor.ID, body, true, false)
	case "recipe":
		item, e := loadRecipe(ctx, a.db, id, false)
		if e != nil {
			return "", e
		}
		body := recipeSnapshot(item)
		body.Version = in.Version
		if err = decodeMCPArguments(raw, &body); err != nil {
			return "", err
		}
		_, err = a.persistRecipe(ctx, id, item.GroupID, actor.ID, body, true, false)
	}
	return in.ID, err
}

func (a *App) mcpUpload(ctx context.Context, actor User, args map[string]any) (string, error) {
	key, _ := args["id"].(string)
	kind, id, err := parseMCPRecordID(key)
	if err != nil {
		return "", err
	}
	if kind == "recipe" {
		return "", fail(422, "validation", "配方不支持上传图片")
	}
	filename, _ := args["filename"].(string)
	if strings.TrimSpace(filename) == "" || filename == "." || filename == ".." || strings.ContainsAny(filename, "/\\\x00\r\n") {
		return "", fail(422, "validation", "请使用不含路径的图片文件名")
	}
	encoded, _ := args["image_base64"].(string)
	if int64(len(encoded)) > a.mcpBase64Limit() {
		return "", fail(413, "upload_too_large", "图片超过大小限制")
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(data) == 0 {
		return "", fail(422, "validation", "请提供有效的 Base64 图片内容")
	}
	if _, err = a.mcpFetch(ctx, key); err != nil {
		return "", err
	}
	if kind == "tool" || kind == "other" {
		kind = "product"
	}
	// Include the record in the retry ID. The store also scopes it by uploader.
	retry := fmt.Sprintf("mcp-%x", sha256.Sum256(append([]byte(key+"\x00"), data...)))
	_, _, err = a.storeAttachment(ctx, actor.ID, attachmentUpload{Kind: kind, ParentID: id, ClientID: retry, Filename: filename, Body: bytes.NewReader(data)})
	return key, err
}
