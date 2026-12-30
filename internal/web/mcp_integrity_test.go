package web

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

type integrityArgs = map[string]any

func integrityApp(t *testing.T) (*store.Store, User, Resource, *App, string) {
	db, u, f := testDatabase(t)
	app := newTestApp(db)
	app.cfg.MCPCollaboration = true
	tok := mcpToken(t, db, u, "read write share append", testMCPResource).AccessToken
	return db, u, f, app, tok
}

func TestMCPRejectsUnknownArgumentsBeforeExecution(t *testing.T) {
	db, u, f, a, k := integrityApp(t)
	call := func(tool string, args integrityArgs) toolAnswer { return toolCall(t, a, k, tool, args) }
	required := func(tool string, args integrityArgs) integrityArgs {
		t.Helper()
		o := call(tool, args)
		if o.isError {
			t.Fatal(tool, o.texts[0])
		}
		return o.structured
	}
	fresh := func(name string) string {
		return required("create_resource", integrityArgs{"filename": name + ".txt", "content": "a\n"})["id"].(string)
	}
	restore := fresh("old")
	required("update_resource", integrityArgs{"resource": restore, "content": "b\n", "base_version": 1})
	rm := fresh("delete")
	folder := required("create_folder", integrityArgs{"path": "dry-folder"})["id"]
	other := required("create_folder", integrityArgs{"path": "dry-remove"})["id"]
	ack := required("read_increments", integrityArgs{"resource": f.ID})["ack"]
	l := required("share_resource", integrityArgs{"resource": f.ID, "max_uses": 1})["link_id"]
	cases := map[string]integrityArgs{
		"agent_identity": {}, "list_folders": {}, "list_resources": {}, "list_tags": {},
		"read_resource": {"resource": f.ID}, "list_versions": {"resource": f.ID}, "diff_versions": {"resource": restore},
		"create_resource": {"filename": "probe.txt", "content": "example"}, "create_folder": {"path": "dry-create"},
		"update_folder": {"folder": folder, "name": "renamed"}, "move_resource": {"resource": f.ID, "folder": folder},
		"delete_folder": {"folder": other}, "delete_resource": {"resource": rm},
		"update_resource": {"resource": fresh("update"), "base_version": 1, "content": "b\n"},
		"edit_resource":   {"resource": fresh("edit"), "base_version": 1, "edits": []integrityArgs{{"old_text": "a", "new_text": "z"}}},
		"restore_version": {"resource": restore, "version": 1, "base_version": 2},
		"share_resource":  {"resource": f.ID, "max_uses": 1}, "unshare_resource": {"resource": f.ID, "link": l},
		"tag_resource": {"resource": f.ID, "add": []string{"dry"}}, "append_resource": {"resource": f.ID, "request_id": uuid.NewString(), "text": "xyz"},
		"read_increments": {"resource": f.ID}, "ack_increments": {"resource": f.ID, "ack": ack},
	}
	for _, tool := range a.mcpToolList() {
		args, ok := cases[tool.Name]
		if !ok {
			t.Fatal("missing valid call for", tool.Name)
		}
		args["dry_run"] = true
		got := call(tool.Name, args)
		if !got.isError || !strings.HasPrefix(got.texts[0], "invalid_arguments:") {
			t.Errorf("%s accepted dry_run", tool.Name)
		}
	}
	required("read_resource", integrityArgs{"resource": rm})
	if links, err := db.ListShares(t.Context(), u.ID, f.ID, time.Now()); err != nil || len(links) != 1 || links[0].ID != l {
		t.Fatal(links, err)
	}
	if got := required("read_resource", integrityArgs{"resource": restore}); got["version"] != float64(2) || got["text"] != "b\n" {
		t.Fatal(got)
	}
	if got := required("read_resource", integrityArgs{"resource": f.ID}); got["version"] != float64(1) || got["folder_id"] != nil {
		t.Fatal(got)
	}
	if got := required("list_folders", integrityArgs{}); len(got["folders"].([]any)) != 2 {
		t.Fatal(got)
	}
}

func TestMCPRejectsAmbiguousVersionWrites(t *testing.T) {
	db, u, f, a, k := integrityApp(t)
	if got := toolCall(t, a, k, "update_resource", integrityArgs{"resource": f.ID, "base_version": 1, "content": "second\n"}); got.isError {
		t.Fatal(got.texts)
	}
	for _, tc := range []struct{ tool, fields string }{
		{"restore_version", `"version":0,"version":1`},
		{"restore_version", `"version":1,"version":null`},
		{"restore_version", `"VERSION":1`},
		{"restore_version", `"version":1,"base_version":2`},
		{"edit_resource", `"edits":[{"old_text":"second","new_text":"third","new\u005ftext":"bad"}]`},
		{"edit_resource", `"edits":[{"old_text":"second","new_text":"third","dry_run":true}]`},
		{"edit_resource", `"edits":[{"old_text":"second","new_text":"third","replace_all":null}]`},
		{"update_resource", `"content":"third","filename":null`},
	} {
		raw := json.RawMessage(fmt.Sprintf(`{"resource":%q,"base_version":2,%s}`, f.ID, tc.fields))
		_, reply := (mcpRequest{token: k, version: mcpModernVersion, modern: true, method: "tools/call", params: integrityArgs{"name": tc.tool, "arguments": raw}}).send(a)
		got := reply["result"].(integrityArgs)
		if got["isError"] != true || !strings.Contains(fmt.Sprint(got["content"]), "invalid_arguments:") {
			t.Error(tc, got)
		}
	}
	if got := toolCall(t, a, k, "update_resource", integrityArgs{"resource": f.ID, "base_version": 3, "content": "second\n"}); !got.isError || !strings.HasPrefix(got.texts[0], "version_conflict:") {
		t.Fatal(got)
	}
	if got := toolCall(t, a, k, "tag_resource", integrityArgs{"resource": f.ID}); !got.isError || !strings.HasPrefix(got.texts[0], "invalid_arguments:") {
		t.Fatal(got)
	}
	cur, err := db.ResourceForOwner(t.Context(), u.ID, f.ID)
	if err != nil || cur.Version != 2 || cur.Filename != f.Filename {
		t.Fatal(cur, err)
	}
}

func TestMCPResourceIdentitySurvivesNameReuse(t *testing.T) {
	db, u, f, a, k := integrityApp(t)
	ctx := t.Context()
	call := func(tool string, args integrityArgs) toolAnswer { return toolCall(t, a, k, tool, args) }
	if got := call("delete_resource", integrityArgs{"resource": f.ID}); got.isError {
		t.Fatal(got)
	}
	b, err := db.CreateResource(ctx, u.ID, f.ID, f.Filename, []byte("unrelated\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"read_resource", "read_increments", "share_resource", "delete_resource"} {
		if got := call(tool, integrityArgs{"resource": f.ID}); !got.isError {
			t.Fatal(tool, got)
		}
	}
	if links, err := db.ListShares(ctx, u.ID, b.ID, time.Now()); err != nil || len(links) != 0 {
		t.Fatal(links, err)
	}
	for _, ref := range []string{f.Filename, b.ID[:8]} {
		if got := call("read_resource", integrityArgs{"resource": ref}); got.structured["id"] != b.ID {
			t.Fatal(got)
		}
		for tool, args := range map[string]integrityArgs{
			"update_resource": {"content": "overwrite", "base_version": 1},
			"edit_resource":   {"edits": []integrityArgs{{"old_text": "unrelated", "new_text": "overwrite"}}, "base_version": 1},
			"restore_version": {"version": 1, "base_version": 2},
		} {
			args["resource"] = ref
			if got := call(tool, args); !got.isError || !strings.HasPrefix(got.texts[0], "invalid_arguments:") {
				t.Fatal(tool, got)
			}
		}
	}
	if got := call("read_resource", integrityArgs{"resource": strings.ToUpper(b.ID)}); got.structured["text"] != "unrelated\n" || got.structured["version"] != float64(1) {
		t.Fatal(got)
	}
	if got := call("update_resource", integrityArgs{"resource": "https://cfg.test/resources/" + b.ID, "content": "intended", "base_version": 1}); got.isError || got.structured["id"] != b.ID {
		t.Fatal(got)
	}
}

func TestMCPAtomicFolderUpdates(t *testing.T) {
	db, u, f, a, k := integrityApp(t)
	call := func(tool string, args integrityArgs) toolAnswer { return toolCall(t, a, k, tool, args) }
	create := func(path string) string {
		t.Helper()
		o := call("create_folder", integrityArgs{"path": path})
		if o.isError {
			t.Fatal(o)
		}
		return o.structured["id"].(string)
	}
	src, dest := create("src"), create("dest")
	child := create("src/child")
	create("dest/conflict")
	if got := call("move_resource", integrityArgs{"resource": f.ID, "folder": "/resources?folder=" + src}); got.isError {
		t.Fatal(got)
	}
	for tool, args := range map[string]integrityArgs{
		"create_folder":   {"path": "unintended", "parent": " "},
		"create_resource": {"filename": "unintended.txt", "content": "text", "folder": ""},
	} {
		if got := call(tool, args); !got.isError || !strings.HasPrefix(got.texts[0], "invalid_arguments:") {
			t.Fatal(tool, got)
		}
	}
	for _, ref := range []string{"https://cfg.test/resources/" + f.ID, "https://cfg.test/resources", "/resources?folder=" + src + "&folder=" + dest, "//", "https://foreign.test/resources?folder=" + src, "https://cfg.test/resources?folder="} {
		if got := call("move_resource", integrityArgs{"resource": f.ID, "folder": ref}); !got.isError {
			t.Fatal(ref, got)
		}
	}
	if rec, err := db.ResourceForOwner(t.Context(), u.ID, f.ID); err != nil || rec.FolderID != src {
		t.Fatal(rec, err)
	}
	for target, name := range map[string]string{dest: "conflict", child: "cycle"} {
		if got := call("update_folder", integrityArgs{"folder": src, "parent": target, "name": name}); !got.isError {
			t.Fatal(got)
		}
		if rec, err := db.FolderForOwner(t.Context(), u.ID, src); err != nil || rec.ParentID != "" || rec.Name != "src" {
			t.Fatal(rec, err)
		}
	}
	// Both intermediate paths would collide. Only the final path matters.
	create("dest/src")
	create("renamed")
	if got := call("update_folder", integrityArgs{"folder": src, "parent": dest, "name": "renamed"}); got.isError || got.structured["path"] != "/dest/renamed" {
		t.Fatal(got)
	}
}

func TestMCPReadAndCompareBoundaries(t *testing.T) {
	db, u, f, a, k := integrityApp(t)
	call := func(tool string, args integrityArgs) integrityArgs {
		t.Helper()
		args["resource"] = f.ID
		out := toolCall(t, a, k, tool, args)
		if out.isError {
			t.Fatal(tool, out.texts)
		}
		return out.structured
	}
	save := func(base int, text string) {
		t.Helper()
		call("update_resource", integrityArgs{"content": text, "base_version": base})
	}
	diff := func(from, to int) integrityArgs { return call("diff_versions", integrityArgs{"from": from, "to": to}) }
	save(1, "answer=42")
	if got := diff(1, 2); got["format_only"] != true || got["added"] != float64(0) || got["removed"] != float64(0) {
		t.Fatal(got)
	}
	save(2, "answer=42\n"+strings.Repeat("a\n", 2001))
	if got := diff(1, 3); got["added"] != float64(2001) {
		t.Fatal(got)
	}
	if got := diff(3, 1); got["removed"] != float64(2001) {
		t.Fatal(got)
	}
	save(3, strings.Repeat("b\n", 2001))
	if got := diff(3, 4); got["added"] != float64(-1) || got["removed"] != float64(-1) || got["too_large"] != true || got["diff"] != nil {
		t.Fatal(got)
	}

	value := utf8BOM + strings.Repeat("文", 2100)
	save(4, value)
	full := call("read_resource", integrityArgs{})
	first := call("read_resource", integrityArgs{"limit": 4096})
	second := call("read_resource", integrityArgs{"limit": 4096, "offset": first["next_offset"], "version": 5})
	joined := first["text"].(string) + second["text"].(string)
	if joined != value || full["text"] != joined || first["length"] != float64(len(value)) || second["offset"] != first["next_offset"] {
		t.Fatal("chunked UTF-8 lost bytes")
	}
	rename := call("update_resource", integrityArgs{"content": joined, "base_version": 5, "name": "renamed"})
	head, err := db.ResourceForOwner(t.Context(), u.ID, f.ID)
	if err != nil || head.Version != 5 || head.ContentSHA256 != full["sha256"] || rename["new_version"] != false {
		t.Fatal(rename, err)
	}
}

func TestMCPAppendRetryBindsAllReferences(t *testing.T) {
	db, u, f, a, k := integrityApp(t)
	b, err := db.CreateResource(t.Context(), u.ID, "B", "other.txt", []byte("second\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{f.Filename, b.ID}, {f.ID, b.Filename}, {f.ID, b.ID}} {
		args := integrityArgs{"request_id": uuid.NewString(), "text": "retry\n"}
		appendTo := func(ref string) toolAnswer { args["resource"] = ref; return toolCall(t, a, k, "append_resource", args) }
		if got := appendTo(pair[0]); got.structured["replayed"] != false {
			t.Fatal(got)
		}
		if got := appendTo(pair[1]); !got.isError || !strings.HasPrefix(got.texts[0], "idempotency_conflict:") {
			t.Fatal(got)
		}
		if got := appendTo(f.ID); got.structured["replayed"] != true {
			t.Fatal(got)
		}
	}
	if h, err := db.ResourceForOwner(t.Context(), u.ID, b.ID); err != nil || h.Version != 1 {
		t.Fatal(h, err)
	}
}
