package web

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

func TestMCPFolderManagement(t *testing.T) {
	db, alice, rootFile := testDatabase(t)
	app := newTestApp(db)
	ctx := context.Background()
	token := mcpToken(t, db, alice, "", testMCPResource).AccessToken

	// Empty folder tree at start.
	initial := toolCall(t, app, token, "list_folders", nil)
	if initial.isError || len(initial.structured["folders"].([]any)) != 0 {
		t.Fatalf("initial list_folders: %v %v", initial.texts, initial.structured)
	}

	// Idempotent nested slash-path folder creation.
	created := toolCall(t, app, token, "create_folder", map[string]any{"path": "/work/specs/2026"})
	if created.isError || created.structured["path"] != "/work/specs/2026" || created.structured["created"] != true || created.structured["items"] != float64(0) {
		t.Fatalf("create_folder nested: %v %v", created.texts, created.structured)
	}
	leafID := created.structured["id"].(string)

	again := toolCall(t, app, token, "create_folder", map[string]any{"path": "/WORK/SPECS/2026"})
	if again.isError || again.structured["id"] != leafID || again.structured["created"] != false {
		t.Fatalf("create_folder idempotent: %v %v", again.texts, again.structured)
	}

	// list_folders full hierarchy vs parent filters.
	allFolders := toolCall(t, app, token, "list_folders", map[string]any{"parent": ""})
	if allFolders.isError || len(allFolders.structured["folders"].([]any)) != 3 {
		t.Fatalf("list_folders all: %v %v", allFolders.texts, allFolders.structured)
	}
	topOnly := toolCall(t, app, token, "list_folders", map[string]any{"parent": "/"})
	if topOnly.isError || len(topOnly.structured["folders"].([]any)) != 1 || topOnly.structured["folders"].([]any)[0].(map[string]any)["path"] != "/work" {
		t.Fatalf("list_folders root: %v %v", topOnly.texts, topOnly.structured)
	}
	workChildren := toolCall(t, app, token, "list_folders", map[string]any{"parent": "/work"})
	if workChildren.isError || len(workChildren.structured["folders"].([]any)) != 1 || workChildren.structured["folders"].([]any)[0].(map[string]any)["path"] != "/work/specs" {
		t.Fatalf("list_folders /work: %v %v", workChildren.texts, workChildren.structured)
	}

	// Create resource directly inside a folder, and verify read_resource and list_resources(folder=...).
	spec := toolCall(t, app, token, "create_resource", map[string]any{
		"content":  "hello folder\n",
		"filename": "design.md",
		"folder":   "/work/specs/2026",
	})
	if spec.isError || spec.structured["folder_id"] != leafID || spec.structured["folder_path"] != "/work/specs/2026" {
		t.Fatalf("create_resource in folder: %v %v", spec.texts, spec.structured)
	}
	specID := spec.structured["id"].(string)

	readSpec := toolCall(t, app, token, "read_resource", map[string]any{"resource": specID})
	if readSpec.isError || readSpec.structured["folder_id"] != leafID || readSpec.structured["folder_path"] != "/work/specs/2026" {
		t.Fatalf("read_resource folder metadata: %v %v", readSpec.texts, readSpec.structured)
	}

	// Binary resource inside a folder also reports folder_id and folder_path.
	png, err := db.CreateResourceWithFallbackUploadInFolder(ctx, alice.ID, leafID, "", "Diagram", "diagram.png", append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...), "")
	if err != nil {
		t.Fatal(err)
	}
	readPNG := toolCall(t, app, token, "read_resource", map[string]any{"resource": png.ID})
	if readPNG.isError || readPNG.structured["binary"] != true || readPNG.structured["folder_id"] != leafID || readPNG.structured["folder_path"] != "/work/specs/2026" {
		t.Fatalf("read_resource binary folder metadata: %v %v", readPNG.texts, readPNG.structured)
	}

	rootList := toolCall(t, app, token, "list_resources", map[string]any{"folder": "/"})
	if rootList.isError || rootList.structured["total"] != float64(1) {
		t.Fatalf("list_resources root: %v %v", rootList.texts, rootList.structured)
	}
	leafList := toolCall(t, app, token, "list_resources", map[string]any{"folder": "/work/specs/2026"})
	if leafList.isError || leafList.structured["total"] != float64(2) {
		t.Fatalf("list_resources leaf: %v %v", leafList.texts, leafList.structured)
	}

	// Move rootFile into the folder, then check duplicate filename conflict, then move back to /.
	moved := toolCall(t, app, token, "move_resource", map[string]any{"resource": rootFile.ID, "folder": "/work/specs"})
	if moved.isError || moved.structured["folder_path"] != "/work/specs" {
		t.Fatalf("move_resource into folder: %v %v", moved.texts, moved.structured)
	}
	dup, err := db.CreateResource(ctx, alice.ID, "", "design.md", []byte("root copy\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	dupMove := toolCall(t, app, token, "move_resource", map[string]any{"resource": dup.ID, "folder": leafID})
	if !dupMove.isError || !strings.HasPrefix(dupMove.texts[0], "conflict:") {
		t.Fatalf("expected conflict prefix on duplicate filename move, got: %v", dupMove.texts)
	}
	backToRoot := toolCall(t, app, token, "move_resource", map[string]any{"resource": rootFile.ID, "folder": "/"})
	if backToRoot.isError || backToRoot.structured["folder_id"] != nil || backToRoot.structured["folder_path"] != nil {
		t.Fatalf("move_resource to root: %v %v", backToRoot.texts, backToRoot.structured)
	}

	// update_folder: cycle refusal, root refusal, and rename + move to root.
	cycle := toolCall(t, app, token, "update_folder", map[string]any{"folder": "/work", "parent": "/work/specs/2026"})
	if !cycle.isError || !strings.HasPrefix(cycle.texts[0], "conflict:") {
		t.Fatalf("expected conflict prefix on folder cycle, got: %v", cycle.texts)
	}
	rootEdit := toolCall(t, app, token, "update_folder", map[string]any{"folder": "/", "name": "nope"})
	if !rootEdit.isError || !strings.HasPrefix(rootEdit.texts[0], "invalid_arguments:") {
		t.Fatalf("expected invalid_arguments on root update, got: %v", rootEdit.texts)
	}
	promoted := toolCall(t, app, token, "update_folder", map[string]any{"folder": "/work/specs", "parent": "/", "name": "archive"})
	if promoted.isError || promoted.structured["path"] != "/archive" {
		t.Fatalf("update_folder promote+rename: %v %v", promoted.texts, promoted.structured)
	}

	// delete_folder refuses if any encrypted resource is inside a subfolder, leaving everything intact.
	sealedID := uuid.NewString()
	if _, err := db.CreateSealedResourceInFolder(ctx, alice.ID, sealedID, leafID, "", store.SealedPart{
		Content: append([]byte("PMr1"), bytes.Repeat([]byte("S"), 48)...),
		Meta:    append([]byte("PMm1"), bytes.Repeat([]byte("M"), 40)...),
	}, bytes.Repeat([]byte{9}, 60)); err != nil {
		t.Fatal(err)
	}
	refusedDel := toolCall(t, app, token, "delete_folder", map[string]any{"folder": "/archive"})
	if !refusedDel.isError || !strings.HasPrefix(refusedDel.texts[0], "encrypted_resource:") {
		t.Fatalf("expected encrypted_resource refusal on delete_folder, got: %v", refusedDel.texts)
	}
	if _, err := db.ResourceForOwner(ctx, alice.ID, specID); err != nil {
		t.Fatalf("plain resource inside refused folder deletion disappeared: %v", err)
	}

	// Once the encrypted resource is moved out to root, delete_folder moves plain resources to trash and revokes their links.
	if err := db.MoveResource(ctx, alice.ID, sealedID, ""); err != nil {
		t.Fatal(err)
	}
	shared := toolCall(t, app, token, "share_resource", map[string]any{"resource": specID})
	if shared.isError {
		t.Fatalf("share_resource: %v", shared.texts)
	}
	shareURL := shared.structured["url"].(string)

	deleted := toolCall(t, app, token, "delete_folder", map[string]any{"folder": "/archive"})
	if deleted.isError || deleted.structured["deleted"] != true || deleted.structured["trashed_resources"] != float64(2) || deleted.structured["revoked_links"] != float64(1) || deleted.structured["purge_after"] == nil {
		t.Fatalf("delete_folder: %v %v", deleted.texts, deleted.structured)
	}
	if opened := call(app, http.MethodGet, shareURL, "", ""); opened.Code == http.StatusOK {
		t.Fatal("share link still works after delete_folder")
	}
	restored, err := db.RestoreResource(ctx, alice.ID, specID, time.Now().UTC())
	if err != nil || restored.FolderID != "" {
		t.Fatalf("expected trashed folder resource to restore cleanly to root, got folder=%q err=%v", restored.FolderID, err)
	}
}

func TestMCPErrorPrefixes(t *testing.T) {
	db, alice, example := testDatabase(t)
	app := newTestApp(db)
	ctx := context.Background()
	token := mcpToken(t, db, alice, "", testMCPResource).AccessToken

	if _, err := db.CreateResource(ctx, alice.ID, example.Name, "second.txt", []byte("two\n"), ""); err != nil {
		t.Fatal(err)
	}
	quick, _, err := db.CreateQuickShare(ctx, alice.ID, "quick.txt", []byte("q\n"), time.Hour, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	sealedID := uuid.NewString()
	if _, err := db.CreateSealedResource(ctx, alice.ID, sealedID, store.SealedPart{
		Content: append([]byte("PMr1"), bytes.Repeat([]byte("S"), 48)...),
		Meta:    append([]byte("PMm1"), bytes.Repeat([]byte("M"), 40)...),
	}, bytes.Repeat([]byte{9}, 60)); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		tool   string
		args   map[string]any
		prefix string
	}{
		{"read_resource", map[string]any{"resource": ""}, "invalid_arguments:"},
		{"read_resource", map[string]any{"resource": "nonexistent-file.txt"}, "not_found:"},
		{"read_resource", map[string]any{"resource": example.Name}, "ambiguous_resource:"},
		{"read_resource", map[string]any{"resource": sealedID}, "encrypted_resource:"},
		{"restore_version", map[string]any{"resource": sealedID, "base_version": 2, "version": 1}, "encrypted_resource:"},
		{"restore_version", map[string]any{"resource": quick.ID, "base_version": 2, "version": 1}, "read_only_resource:"},
		{"restore_version", map[string]any{"resource": example.ID, "version": 1}, "invalid_arguments:"},
		{"restore_version", map[string]any{"resource": example.ID, "version": 1, "base_version": 2, "dry_run": true}, "invalid_arguments:"},
		{"restore_version", map[string]any{"resource": example.ID, "base_version": 2, "version": 2}, "invalid_arguments:"},
		{"update_resource", map[string]any{"resource": example.ID, "base_version": 99, "content": "x"}, "version_conflict:"},
		{"edit_resource", map[string]any{"resource": example.ID, "base_version": 1, "edits": []map[string]any{{"old_text": "missing", "new_text": "y"}}}, "edit_mismatch:"},
		{"update_resource", map[string]any{"resource": quick.ID, "base_version": 1, "content": "x"}, "read_only_resource:"},
		{"create_resource", map[string]any{"content": strings.Repeat("a", int(app.cfg.MaxContent)+1)}, "content_too_large:"},
	}
	for _, tc := range cases {
		res := toolCall(t, app, token, tc.tool, tc.args)
		if !res.isError || len(res.texts) == 0 || !strings.HasPrefix(res.texts[0], tc.prefix) {
			t.Errorf("%s(%v): want prefix %q, got isError=%v texts=%v", tc.tool, tc.args, tc.prefix, res.isError, res.texts)
		}
	}
}

func TestMCPInstructionsStayCompactAndDistinctFromTools(t *testing.T) {
	if len(mcpInstructions) > 320 {
		t.Fatalf("mcpInstructions grew to %d bytes; keep <= 320 because some clients append it to every tool description", len(mcpInstructions))
	}
	for _, want := range []string{"PlainMote (pmt)", "ask what to do", "version_conflict:", "ambiguous_resource:", "master password"} {
		if !strings.Contains(mcpInstructions, want) {
			t.Errorf("mcpInstructions missing %q", want)
		}
	}
	for _, tool := range mcpCollaborationTools {
		if strings.Contains(tool.Description, mcpInstructions) || strings.Contains(tool.Description, "\n\n") {
			t.Errorf("tool %s description unexpectedly embeds multi-paragraph server instructions: %q", tool.Name, tool.Description)
		}
	}
}
