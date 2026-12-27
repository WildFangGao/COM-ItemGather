package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func scopedGrant(t *testing.T, env *testEnvironment, owner *testClient, scope string, edit bool) testMCPCredentials {
	t.Helper()
	client := registerTestMCPClient(t, owner)
	pending, verifier := beginScopedMCPAuthorization(t, env, client, scope)
	path := "/api/mcp/oauth/requests/" + pending
	status, data := owner.request(t, "GET", path, nil)
	assertStatus(t, status, 200, data)
	if decodeTestJSON[map[string]string](t, data)["scope"] != mcpEditScope {
		t.Fatal("consent page must offer the requested edit permission")
	}
	status, data = owner.request(t, "POST", path, map[string]bool{"allow": true, "edit": edit})
	assertStatus(t, status, 200, data)
	callback, err := url.Parse(decodeTestJSON[map[string]string](t, data)["redirect_uri"])
	if err != nil {
		t.Fatal(err)
	}
	status, data = testMCPTokenForm(t, env, url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "code": {callback.Query().Get("code")},
		"redirect_uri": {"http://127.0.0.1:8888/callback"}, "code_verifier": {verifier}, "resource": {env.app.mcpResource()}})
	assertStatus(t, status, 200, data)
	cred := decodeTestJSON[testMCPCredentials](t, data)
	cred.ClientID = client
	expected := mcpReadScope
	if edit {
		expected = mcpEditScope
	}
	if cred.Scope != expected {
		t.Fatalf("consent granted %q, expected %q", cred.Scope, expected)
	}
	return cred
}

func rejectWrite(t *testing.T, env *testEnvironment, token, name string, args any) {
	t.Helper()
	status, data, _ := testMCPRequest(t, env, token, "tools/call", map[string]any{"name": name, "arguments": args})
	assertStatus(t, status, 200, data)
	var msg struct {
		Error  json.RawMessage
		Result *mcp.CallToolResult
	}
	if json.Unmarshal(data, &msg) != nil || (len(msg.Error) == 0 && (msg.Result == nil || !msg.Result.IsError)) {
		t.Fatalf("unsafe %s accepted: %.400s", name, data)
	}
	// The schema validator names rejected keys such as "created_by".
	// Check actual account values and nested conflict payloads, not the input key.
	var uid string
	if err := env.db.QueryRow("SELECT id FROM users LIMIT 1").Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(uid)) || bytes.Contains(data, []byte("submitted")) {
		t.Fatal("private conflict details leaked")
	}
}

func TestMCPEditConsentAndIsolation(t *testing.T) {
	env := newTestEnvironment(t, nil)
	c := newAdminClient(t, env)
	item := catalogItem(t, c, "products", "书", nil)
	args := map[string]any{"id": "product:" + item.ID, "version": item.Version, "changes": map[string]any{"description": "unauthorized"}}
	client := registerTestMCPClient(t, c)
	pending, _ := beginTestMCPAuthorization(t, env, client)
	status, data := c.request(t, "POST", "/api/mcp/oauth/requests/"+pending, map[string]bool{"allow": true, "edit": true})
	assertStatus(t, status, 422, data)
	reader := scopedGrant(t, env, c, mcpEditScope, false)
	editor := scopedGrant(t, env, c, mcpWriteScope+" "+mcpReadScope, true)
	for _, cred := range []testMCPCredentials{reader, editor, reader} {
		status, data, headers := testMCPRequest(t, env, cred.AccessToken, "tools/list", map[string]any{})
		cache := headers.Get("Cache-Control")
		if (!strings.Contains(cache, "no-cache") && !strings.Contains(cache, "no-store")) || !strings.Contains(strings.Join(headers.Values("Vary"), ","), "Authorization") {
			t.Fatal("discovery must not be cached across grants")
		}
		assertStatus(t, status, 200, data)
		var msg struct{ Result struct{ Tools []mcp.Tool } }
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, tool := range msg.Result.Tools {
			write := tool.Name == "update_record" || tool.Name == "upload_image"
			if tool.Annotations == nil || tool.Annotations.ReadOnlyHint == write || write != strings.Contains(encodeJSON(tool.Meta), mcpWriteScope) {
				t.Fatalf("bad tool metadata: %s", tool.Name)
			}
			got[tool.Name] = true
		}
		edit := cred.Scope == mcpEditScope
		if got["update_record"] != edit || got["upload_image"] != edit || len(got) != map[bool]int{true: 6, false: 4}[edit] {
			t.Fatalf("unsafe tools %v", got)
		}
		info := testMCPData[map[string]any](t, testMCPCall(t, env, cred.AccessToken, "get_library_info", map[string]any{}))
		names := mcpToolNames(cred.Scope)
		if len(names) != len(got) || info["fields"].(map[string]any)["scope"] != "当前连接在服务端可用的工具为 "+strings.Join(names, ", ") {
			t.Fatalf("inconsistent discovery diagnostics %v", names)
		}
		for name := range got {
			if !slices.Contains(names, name) {
				t.Fatalf("missing diagnostic for %s", name)
			}
		}
		if info["scope"] != cred.Scope {
			t.Fatalf("wrong library scope: %v", info["scope"])
		}
	}
	rejectWrite(t, env, reader.AccessToken, "update_record", args)
	rejectWrite(t, env, reader.AccessToken, "upload_image", map[string]any{"id": "product:" + item.ID, "filename": "p.png", "image_base64": testImage64(t, 8)})
	rejectWrite(t, env, editor.AccessToken, "delete_record", map[string]any{"id": "product:" + item.ID})
	status, data = testMCPTokenForm(t, env, url.Values{"grant_type": {"refresh_token"}, "client_id": {reader.ClientID}, "refresh_token": {reader.RefreshToken}, "scope": {mcpEditScope}})
	assertStatus(t, status, 400, data)
	status, data = testMCPTokenForm(t, env, url.Values{"grant_type": {"refresh_token"}, "client_id": {editor.ClientID}, "refresh_token": {editor.RefreshToken}, "scope": {mcpEditScope}})
	assertStatus(t, status, 200, data)
	next := decodeTestJSON[testMCPCredentials](t, data)
	if next.Scope != mcpEditScope {
		t.Fatal("lost edit consent on refresh")
	}
	status, data = c.request(t, "GET", "/api/mcp/connections", nil)
	assertStatus(t, status, 200, data)
	var grants struct{ Items []MCPGrant }
	if err := json.Unmarshal(data, &grants); err != nil {
		t.Fatal(err)
	}
	if len(grants.Items) != 2 {
		t.Fatal("expected both connections")
	}
	for _, g := range grants.Items {
		if !slices.Equal(g.Tools, mcpToolNames(g.Scope)) {
			t.Fatalf("wrong settings tools %v", g.Tools)
		}
		if g.Scope == mcpEditScope {
			status, data = c.request(t, "DELETE", "/api/mcp/connections/"+g.ID, nil)
			assertStatus(t, status, 200, data)
		}
	}
	status, data = c.request(t, "GET", "/api/mcp/connections", nil)
	assertStatus(t, status, 200, data)
	after := decodeTestJSON[struct{ Items []MCPGrant }](t, data)
	for _, g := range after.Items {
		if g.RevokedAt != "" && len(g.Tools) != 0 {
			t.Fatal("revoked grant advertised tools")
		}
	}
	status, data, _ = testMCPRequest(t, env, next.AccessToken, "tools/call", map[string]any{"name": "update_record", "arguments": args})
	assertStatus(t, status, 401, data)
}

func TestMCPEditRecord(t *testing.T) {
	env := newTestEnvironment(t, nil)
	c := newAdminClient(t, env)
	token := scopedGrant(t, env, c, "", true).AccessToken
	milk := milkWithFlavors(t, c)
	key := "product:" + milk.ID
	patch := func(id string, v int, fields map[string]any) map[string]any {
		t.Helper()
		result := testMCPCall(t, env, token, "update_record", map[string]any{"id": id, "version": v, "changes": fields})
		out := testMCPData[map[string]any](t, result)
		if out["id"] != id || strings.Contains(encodeJSON(result), c.user.ID) {
			t.Fatal("unexpected result or private data")
		}
		return out["record"].(map[string]any)
	}
	rec := patch(key, milk.Version, map[string]any{"chinese_name": "袋装奶", "description": "新包装"})
	if rec["chinese_name"] != "袋装奶" || rec["description"] != "新包装" {
		t.Fatal("fields not updated")
	}
	var actor string
	if err := env.db.QueryRow("SELECT actor_id FROM revisions WHERE entity_id=? AND version=?", milk.ID, milk.Version+1).Scan(&actor); err != nil || actor != c.user.ID {
		t.Fatal("wrong revision owner", err)
	}
	child := milk.Variants[0]
	variant := "product:" + child.ID
	rec = patch(variant, child.Version+1, map[string]any{"variant_name": "新口味", "variant_description": "改版", "attributes": []map[string]string{{"key": "颜色", "value": "粉色", "certainty": "asserted"}}})
	if rec["variant_name"] != "新口味" || rec["description"] != "新包装" || rec["parent_product_id"] != milk.ID {
		t.Fatal("child not synchronized")
	}
	for _, bad := range []map[string]any{
		{"id": key, "version": milk.Version, "changes": map[string]string{"description": "stale"}},
		{"id": variant, "version": child.Version + 2, "changes": map[string]string{"chinese_name": "改父级"}},
		{"id": "tool:" + milk.ID, "version": milk.Version + 2, "changes": map[string]string{"description": "wrong kind"}},
	} {
		rejectWrite(t, env, token, "update_record", bad)
	}
	for _, field := range []string{"deleted_at", "parent_deleted_at", "parent_product_id", "item_kind", "created_by", "id", "version", "action", "replace_id", "attachments"} {
		rejectWrite(t, env, token, "update_record", map[string]any{"id": key, "version": milk.Version + 2, "changes": map[string]any{field: "delete", "description": "unsafe"}})
	}
	var n int
	if err := env.db.QueryRow("select count(*) from products where deleted_at is null and description=?", "新包装").Scan(&n); err != nil || n != 4 {
		t.Fatal("unexpected update or delete", err, n)
	}
	tool := catalogItem(t, c, "tools", "铲子", nil)
	patch("tool:"+tool.ID, tool.Version, map[string]any{"english_name": "Shovel"})
	other := catalogItem(t, c, "other-items", "其他", nil)
	patch("other:"+other.ID, other.Version, map[string]any{"description": "仅描述"})
	company := catalogCompany(t, c, "厂商")
	if patch("company:"+company.ID, company.Version, map[string]any{"description": "新简介"})["aliases"] != company.Aliases {
		t.Fatal("partial patch lost aliases")
	}
	idea := createTestIdea(t, c, "test-mcp-idea", "")
	patch("idea:"+idea.ID, idea.Version, map[string]any{"display_title": "灵感标题", "notes": "待处理"})
	group := catalogGroup(t, c, tool)
	status, data := c.request(t, "POST", "/api/recipe-groups/"+group.ID+"/recipes", recipeFields{Name: "配方", OutputQuantity: 2, DevelopmentStatus: "design", Ingredients: []Ingredient{{ProductID: milk.ID, Quantity: 1}}})
	assertStatus(t, status, 201, data)
	recipe := decodeTestJSON[Recipe](t, data)
	ingredientID := func() string {
		t.Helper()
		var id string
		if err := env.db.QueryRow("SELECT id FROM recipe_ingredients WHERE recipe_id=?", recipe.ID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	prior := ingredientID()
	rec = patch("recipe:"+recipe.ID, recipe.Version, map[string]any{"notes": "说明"})
	if ingredientID() != prior || rec["name"] != "配方" || !strings.Contains(encodeJSON(rec["ingredients"]), milk.ID) {
		t.Fatal("recipe patch lost materials")
	}
}

func testImage64(t *testing.T, size int) string {
	t.Helper()
	var b bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for x := 0; x < size; x++ {
		for y := 0; y < size; y++ {
			img.SetRGBA(x, y, color.RGBA{uint8(x * y), uint8(x + y*y), uint8(x * x * y), 255})
		}
	}
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

func TestMCPEditUpload(t *testing.T) {
	env := newTestEnvironment(t, nil)
	c := newAdminClient(t, env)
	token := scopedGrant(t, env, c, mcpEditScope, true).AccessToken
	p := milkWithFlavors(t, c).Variants[0]
	args := map[string]any{"id": "product:" + p.ID, "filename": "奶.png", "image_base64": testImage64(t, 180)}
	if len(encodeJSON(args)) <= 65536 {
		t.Fatal("test must exceed old body limit")
	}
	upload := func() {
		t.Helper()
		result := testMCPData[map[string]any](t, testMCPCall(t, env, token, "upload_image", args))
		att := result["record"].(map[string]any)["attachments"].([]any)
		if len(att) != 1 || att[0].(map[string]any)["name"] != "奶.png" || strings.Contains(encodeJSON(result), "file_path") {
			t.Fatal("incorrect attachment result")
		}
	}
	upload()
	upload()
	var uploader, thumb string
	if err := env.db.QueryRow("SELECT uploader_id,thumbnail_path FROM attachments WHERE product_id=?", p.ID).Scan(&uploader, &thumb); err != nil || uploader != c.user.ID || thumb == "" {
		t.Fatal("missing attribution/thumbnail", err)
	}
	for _, bad := range []string{"not base64!", base64.StdEncoding.EncodeToString([]byte("not a png"))} {
		args["image_base64"] = bad
		rejectWrite(t, env, token, "upload_image", args)
	}
	company := catalogCompany(t, c, "品牌")
	args["id"] = "company:" + company.ID
	args["image_base64"] = testImage64(t, 8)
	upload()
	args["image_base64"] = testImage64(t, 9)
	rejectWrite(t, env, token, "upload_image", args)
	args["replace_id"] = "forbidden"
	rejectWrite(t, env, token, "upload_image", args)
	delete(args, "replace_id")
	args["id"] = "product:" + p.ID
	status, data := c.request(t, "DELETE", "/api/products/"+p.ID, map[string]any{"version": p.Version})
	assertStatus(t, status, 200, data)
	rejectWrite(t, env, token, "upload_image", args)
	rejectWrite(t, env, token, "update_record", map[string]any{"id": args["id"], "version": p.Version + 1, "changes": map[string]string{"variant_name": "不允许"}})
}
