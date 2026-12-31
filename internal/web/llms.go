package web

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"plainmote/internal/store"
)

// handleLLMs serves /llms.txt: the service described for a language model, in
// the llmstxt.org shape - a title, a one-line summary, then sections. It says
// only what this deployment offers: no quick share section where the box is
// off, no page links where the pages do not exist, and nothing at all where neither does.
func (a *App) handleLLMs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writePlainError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if len(a.indexablePages()) == 0 {
		writePlainError(w, http.StatusNotFound, "not found")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", crawlerFileCache)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.WriteString(w, a.llmsText())
}

func (a *App) llmsText() string {
	base := strings.TrimRight(a.cfg.PublicURL, "/")
	var text strings.Builder
	text.WriteString("# PlainMote\n\n")
	text.WriteString("> PlainMote hosts configs, logs, notes and other files at a stable URL. After an update, the same share link returns the latest content. Each link has its own permissions, expiry and use limit, and can be revoked without changing the others. Signed-in files keep version history; a file can be encrypted on its own. curl and MCP clients can read and write the same files.\n\n")
	if a.cfg.SourceURL != "" {
		fmt.Fprintf(&text, "Source code (AGPL-3.0): %s\n\n", a.cfg.SourceURL)
	}

	if a.cfg.AnonymousEnabled {
		fmt.Fprintf(&text, `## Quick share (no account)

Send text or a file and get a link back, on one line:

`+"```"+`
cmd | curl -F 'content=<-' %[1]s/paste
curl -F content=@app.log %[1]s/paste
curl --data-binary @app.log '%[1]s/paste?ttl=1d&filename=app.log'
`+"```"+`

- `+"`ttl`"+`: how long the link works: `+"`10m`"+`, `+"`1h`"+`, `+"`1d`"+`, `+"`7d`"+` or `+"`30d`"+`. Default `+"`%[2]s`"+`.
- `+"`filename`"+`: the name at the end of the link. A form field, or a query parameter with `+"`--data-binary`"+`.
- At most %[3]s, stored byte for byte. UTF-8 text is served as `+"`text/plain; charset=utf-8`"+`; an image, audio or video (recognised by its bytes) as its own type; anything else as `+"`application/octet-stream`"+`, for download.
- Success is `+"`201`"+` with the link. Invalid input returns `+"`400`"+` with a one-line reason. On `+"`429`"+`, wait for the number of seconds in `+"`Retry-After`"+` before trying again.
- `+"`curl %[1]s/paste`"+` prints this usage.

`, base, pasteDefaultTTL, legalBytes(store.AnonymousMaxBytes))
	}

	fmt.Fprintf(&text, `## Share links

- A link looks like `+"`%s/d/<token>/<filename>`"+`. Anyone with the URL can use the link without signing in. GET returns the file bytes for unencrypted files.
- Links start read-only. For ordinary unencrypted UTF-8 text files, the owner can enable writes for everyone who already has the link. POST appends text with a timestamp and source. Editable links also accept PUT to replace the whole file. Send the original ETag in If-Match to avoid overwriting concurrent edits. Use a non-browser client such as curl.
- Responses carry an `+"`ETag`"+` (and `+"`Last-Modified`"+` for stored content): a client that polls a link can send `+"`If-None-Match`"+` and gets `+"`304`"+` with no body while the content is unchanged. `+"`HEAD`"+` is answered too. Successful reads (including HEAD and 304) and writes count toward the use limit. Replaying an append receipt does not consume another use.
- A link to end-to-end encrypted content carries its key after `+"`#`"+`, which is never sent to the server, or is opened with a four-character code. A GET returns only ciphertext, as `+"`%s`"+`; a browser opening the full link decrypts it.
`, base, store.SealedContentType)
	fmt.Fprintf(&text, "- See %s/developers/curl#link-writes for curl examples.\n", base)

	text.WriteString("\n## Accounts\n\n")
	if providers := a.providerLabels(); providers != "" {
		fmt.Fprintf(&text, "- Sign-in is with %s; the service sets no sign-in password of its own.\n", providers)
	}
	fmt.Fprintf(&text, `- An account keeps resources up to %s each. You can compare and restore retained versions. An append advances the version number without creating a separate snapshot. Resources can carry tags: free text of at most 24 characters, one spelling per account whatever the case.
- Owners can create a separate link for each recipient and review access logs.
- End-to-end encryption is optional, under a master password only the owner knows. The browser encrypts the file, its name and filename before upload. Tags and access records remain visible to the service.
`, legalBytes(a.cfg.MaxContent))

	fmt.Fprintf(&text, `
## MCP server

- `+"`%[1]s%[2]s`"+` is a remote MCP server over Streamable HTTP. New connections apply across the account under a single unified authorization (`+"`mcp`"+`) covering every enabled tool; clients do not need to configure separate OAuth scopes.
- Read: `+"`list_folders`"+`, `+"`list_resources`"+`, `+"`list_tags`"+`, `+"`read_resource`"+`, `+"`list_versions`"+` and `+"`diff_versions`"+`.
- Folders & write: `+"`create_folder`"+`, `+"`update_folder`"+`, `+"`create_resource`"+`, `+"`edit_resource`"+` (partial text edits), `+"`update_resource`"+` (replacement), `+"`restore_version`"+` (restore earlier text as a new version), `+"`move_resource`"+`, `+"`tag_resource`"+`, `+"`delete_resource`"+` and `+"`delete_folder`"+`. Supply the base version for edits, replacements and restores. Deletion moves unencrypted files to the trash for 30 days and revokes their links. Apps cannot manage the trash or permanently delete files.
- Share: `+"`share_resource`"+` and `+"`unshare_resource`"+`. Anyone with a valid link can use it.
- No tool decrypts encrypted files or asks for the master password. Unencrypted content an app reads is sent to that app and its model provider.
- A grant stays active until the owner revokes it. Revoking a grant does not revoke existing share links. Revoke those separately. See `+"`%[1]s/developers/mcp`"+` for setup.
`, base, mcpPath)
	if a.cfg.MCPCollaboration {
		text.WriteString("- `agent_identity` shows the grant and instance. `append_resource` adds text exactly as supplied. `read_increments` reads new text since the last confirmed offset, and `ack_increments` saves the file position after processing a page.\n")
	}

	if a.cfg.ContactEmail != "" {
		text.WriteString("\n## Pages\n\n")
		for _, page := range []struct{ path, title, note string }{
			{"/about", "About", "what the service is"},
			{"/privacy", "Privacy Policy", "what is collected and kept"},
			{"/terms", "Terms of Service", "conditions and acceptable use"},
			{"/contact", "Contact", "questions, abuse reports and data requests"},
		} {
			fmt.Fprintf(&text, "- [%s](%s%s): %s\n", page.title, base, page.path, page.note)
		}
	}
	return text.String()
}

func (a *App) providerLabels() string {
	var labels []string
	for _, p := range a.providers() {
		labels = append(labels, p.label)
	}
	return strings.Join(labels, " or ")
}
