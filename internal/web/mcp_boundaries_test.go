package web

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"plainmote/internal/store"
)

const utf8BOM = "\xef\xbb\xbf"

func TestMCPShareRejectsAmbiguousArguments(t *testing.T) {
	db, user, file := testDatabase(t)
	app := newTestApp(db)
	token := mcpToken(t, db, user, "read share", testMCPResource).AccessToken
	for _, invalid := range []map[string]any{
		{"max_use": 1}, {"MAX_USES": 1}, {"max_uses": nil}, {"max_uses": "1"},
		{"max_uses": -1}, {"max_uses": 1.5}, {"max_uses": mcpShareMaxUses + 1},
		{"expires_in": nil}, {"expires_in": ""}, {"expires_in": "  "}, {"expires_in": 7},
		{"expires_in": "0d"}, {"expires_in": "2d-1h"}, {"expires_in": "30d1s"},
		{"name": nil}, {"name": strings.Repeat("名", 101)}, {"dry_run": true},
	} {
		invalid["resource"] = file.ID
		out := toolCall(t, app, token, "share_resource", invalid)
		if !out.isError || !strings.HasPrefix(out.texts[0], "invalid_arguments:") {
			t.Fatalf("unsafe arguments accepted: %v", invalid)
		}
	}
	rejectDuplicate := func(tool, fields string) {
		t.Helper()
		args := json.RawMessage(fmt.Sprintf(`{"resource":%q,%s}`, file.ID, fields))
		_, reply := (mcpRequest{token: token, version: mcpModernVersion, modern: true, method: "tools/call",
			params: map[string]any{"name": tool, "arguments": args}}).send(app)
		result, ok := reply["result"].(map[string]any)
		if !ok || result["isError"] != true || !strings.Contains(fmt.Sprint(result["content"]), "invalid_arguments:") {
			t.Fatalf("%s accepted duplicate keys", tool)
		}
	}
	rejectDuplicate("share_resource", `"max_uses":1,"max\u005fuses":0`)
	rejectDuplicate("share_resource", `"expires_in":"1h","expires_in":"30d"`)
	checkCount := func(want int) {
		t.Helper()
		links, err := db.ListShares(t.Context(), user.ID, file.ID, time.Now())
		if err != nil || len(links) != want {
			t.Fatalf("got %d links, want %d (%v)", len(links), want, err)
		}
	}
	checkCount(0)
	for _, uses := range []int{0, mcpShareMaxUses} {
		out := toolCall(t, app, token, "share_resource", map[string]any{"resource": file.ID, "max_uses": uses, "name": strings.Repeat("名", 100), "expires_in": "1d2h"})
		if out.isError || out.structured["max_uses"] != float64(uses) {
			t.Fatalf("valid limit %d rejected", uses)
		}
		rejectDuplicate("unshare_resource", fmt.Sprintf(`"link":null,"link":%q`, out.structured["link_id"]))
	}
	checkCount(2)
}

func TestMCPReadAndAppendBounds(t *testing.T) {
	db, user, file := testDatabase(t)
	app := newTestApp(db)
	app.cfg.MCPCollaboration = true
	token := mcpToken(t, db, user, "read write share append", testMCPResource).AccessToken
	for tool, fields := range map[string]map[string][]any{
		"read_resource":   {"version": {0, -1, nil, 2147483648}, "limit": {0, 4095, 262145, nil}, "offset": {-1, nil}},
		"diff_versions":   {"from": {0, -1, nil}, "to": {0, 2147483648, nil}},
		"list_versions":   {"limit": {0, 101, nil}, "before": {0, nil}},
		"read_increments": {"limit": {0, 3, 65537, nil}},
	} {
		for field, values := range fields {
			for _, v := range values {
				out := toolCall(t, app, token, tool, map[string]any{"resource": file.ID, field: v})
				if !out.isError || !strings.HasPrefix(out.texts[0], "invalid_arguments:") {
					t.Fatalf("%s %s=%v: %v", tool, field, v, out.texts)
				}
			}
		}
	}
	for _, limit := range []int{4096, 262144} {
		out := toolCall(t, app, token, "read_resource", map[string]any{"resource": file.ID, "limit": limit, "offset": 0, "version": 1})
		if out.isError || out.structured["text"] != "answer=42\n" {
			t.Fatalf("limit %d: %v", limit, out.texts)
		}
	}
	body := strings.Repeat("字", store.MaxAppendBytes/3) + "!"
	args := map[string]any{"resource": file.ID, "request_id": uuid.NewString(), "text": body + "!"}
	rejected := toolCall(t, app, token, "append_resource", args)
	if !rejected.isError || !strings.HasPrefix(rejected.texts[0], "content_too_large:") || !strings.Contains(rejected.texts[0], "65536") || !strings.Contains(rejected.texts[0], "UTF-8") {
		t.Fatal("missing append byte limit")
	}
	args["text"] = body
	ok := toolCall(t, app, token, "append_resource", args)
	if ok.isError || ok.structured["version"] != float64(2) {
		t.Fatalf("valid append: %v", ok.texts)
	}
	read := toolCall(t, app, token, "read_resource", map[string]any{"resource": file.ID})
	if read.isError || read.structured["version"] != float64(2) || read.structured["next_offset"] == nil || len(read.structured["text"].(string)) > mcpReadChunk {
		t.Fatal("omitted limit/version did not use defaults")
	}
	// Legacy append storage can skip the pre-append version. A subsequent
	// whole-file save gives both storage modes a retained pair to compare.
	saved := toolCall(t, app, token, "update_resource", map[string]any{"resource": file.ID, "base_version": 2, "content": "answer=42\n" + body + "\n" + body + "\n"})
	if saved.isError || saved.structured["version"] != float64(3) {
		t.Fatal(saved.texts)
	}
	diff := toolCall(t, app, token, "diff_versions", map[string]any{"resource": file.ID})
	preview, _ := diff.structured["diff"].(string)
	if diff.isError || diff.structured["truncated"] != true || diff.structured["added"] != float64(1) || diff.structured["removed"] != float64(0) ||
		!strings.Contains(preview, "字") || len(diff.texts) != 2 || diff.texts[1] != preview {
		t.Fatal("diff preview is missing or metadata changed")
	}
}

func TestMCPUnifiedDiffBudget(t *testing.T) {
	small, cut := unifiedDiff(lineDiff("a\nb\n", "a\nc\n", false), 1, 2)
	if cut || small != "--- version 1\n+++ version 2\n@@ -1,2 +1,2 @@\n a\n-b\n+c\n" {
		t.Fatalf("short diff: %q", small)
	}
	long := strings.Repeat("混🙂", 10000)
	for _, test := range []struct {
		before, after string
		markers       []string
	}{
		{"base\n", "base\n" + strings.Repeat(long+"\n", 7), []string{"+2: 混", "+8: 混"}},
		{long + "\nold\n", long + "\nnew\n", []string{"-2: old", "+2: new"}},
		{long + "以前" + long, long + "现在" + long, []string{"以前", "现在"}},
		{strings.Repeat(long+"\n", 20), "", []string{"-1: 混", "more changes omitted"}},
	} {
		preview, cut := unifiedDiff(lineDiff(test.before, test.after, false), 1, 2)
		if !cut || len(preview) > mcpReadChunk || !utf8.ValidString(preview) || !strings.Contains(preview, "truncated preview") {
			t.Fatalf("invalid preview (%d bytes)", len(preview))
		}
		for _, marker := range test.markers {
			if !strings.Contains(preview, marker) {
				t.Errorf("missing %q", marker)
			}
		}
	}
}

func TestMCPMixedLineEndings(t *testing.T) {
	db, user, _ := testDatabase(t)
	app := newTestApp(db)
	token := mcpToken(t, db, user, "read write", testMCPResource).AccessToken
	ctx := t.Context()
	const initial = "甲\r\ntwo\n甲\ntwo\r\n尾\r一\r\n"
	r, err := db.CreateResource(ctx, user.ID, "", "mixed.txt", []byte(utf8BOM+initial), "utf-8bom")
	if err != nil {
		t.Fatal(err)
	}
	check := func(version int, want string) {
		t.Helper()
		current, err := db.ResourceForOwner(ctx, user.ID, r.ID)
		if err != nil || current.Version != version {
			t.Fatalf("version %d: %v", current.Version, err)
		}
		body, err := db.ReadContent(ctx, current)
		if err != nil || string(body) != utf8BOM+want {
			t.Fatalf("V%d stored %q: %v", version, body, err)
		}
	}
	first := toolCall(t, app, token, "read_resource", map[string]any{"resource": r.ID})
	if first.isError || first.structured["text"] != initial {
		t.Fatal(first.texts)
	}
	rename := toolCall(t, app, token, "update_resource", map[string]any{"resource": r.ID, "base_version": 1, "name": "renamed", "content": first.structured["text"]})
	if rename.isError || rename.structured["new_version"] != false || rename.structured["name"] != "renamed" {
		t.Fatal(rename.texts)
	}
	check(1, initial)
	edit := func(edits ...map[string]any) toolAnswer {
		return toolCall(t, app, token, "edit_resource", map[string]any{"resource": r.ID, "base_version": 1, "edits": edits})
	}
	same := edit(map[string]any{"old_text": "甲\ntwo", "new_text": "甲\r\ntwo", "replace_all": true})
	if same.isError || same.structured["new_version"] != false {
		t.Fatal(same.texts)
	}
	check(1, initial)
	change := map[string]any{"old_text": "甲\ntwo", "new_text": "乙\nTWO", "replace_all": true}
	bad := edit(change, map[string]any{"old_text": "missing", "new_text": "never"})
	if !bad.isError {
		t.Fatal("partial edit succeeded")
	}
	check(1, initial)
	ok := edit(change, map[string]any{"old_text": "TWO\n尾\n一", "new_text": "second\n尾\n一"})
	if ok.isError || ok.structured["replacements"] != float64(3) {
		t.Fatal(ok.texts)
	}
	const edited = "乙\r\nTWO\n乙\nsecond\r\n尾\r一\r\n"
	check(2, edited)
	old := toolCall(t, app, token, "read_resource", map[string]any{"resource": r.ID, "version": 1})
	if old.isError || old.structured["text"] != initial || old.structured["sha256"] != first.structured["sha256"] {
		t.Fatal(old.texts)
	}
	const next = "新\n内容\r\n"
	update := toolCall(t, app, token, "update_resource", map[string]any{"resource": r.ID, "base_version": 2, "content": next})
	if update.isError {
		t.Fatal(update.texts)
	}
	check(3, next)
}

func TestMCPLineEndingConventions(t *testing.T) {
	for _, br := range []string{"\r\n", "\n", "\r"} {
		src := "a" + br + "b" + br
		want := "a" + br + "B" + br + "c" + br
		if got := mcpWholeText(src, "a\nB\nc\n"); got != want {
			t.Errorf("full %q: %q", br, got)
		}
		if got := mcpUniformBreak(src); got != br {
			t.Errorf("detected %q, want %q", got, br)
		}
	}
	if got := mcpReplaceMixed("a\r\nb\nc\r\n", "a\nb\nc\n", "a\nb\n", "A\nB\nnew\n", "\r\n"); got != "A\r\nB\nnew\r\nc\r\n" {
		t.Errorf("extra break: %q", got)
	}
	if got := mcpReplaceMixed("one\r\ntwo\nthree\r\n", "one\ntwo\nthree\n", "one", "ONE", "\r\n"); got != "ONE\r\ntwo\nthree\r\n" {
		t.Errorf("unrelated line changed: %q", got)
	}
}
