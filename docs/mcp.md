# MCP server

English | [简体中文](mcp.zh-CN.md)

`/mcp` is a remote [Model Context Protocol](https://modelcontextprotocol.io) server. AI apps such as Claude, ChatGPT, Cursor and Codex connect to it and, once the account owner has authorized them in a browser, can list, read, save, create and move resources to the trash, and create and revoke share links if the owner allows it.

An app cannot permanently delete resources or view, restore or empty the trash; it also cannot read access history, change the account or read end-to-end encrypted content. Unencrypted content an app reads is sent to that app and to the model provider it uses.

## Connecting an app

The server address is the deployment's address followed by `/mcp`, for example `https://plainmote.link/mcp`. The developer page `/developers/mcp` gives the steps below for each app with the deployment's own address filled in.

| App | How to add the server |
| --- | --- |
| Claude Code | `claude mcp add --transport http --scope user plainmote <address>`, then `/mcp` in Claude Code to authorize |
| Codex | `codex mcp add plainmote --url <address>`, which opens a browser to authorize; if it does not, `codex mcp login plainmote` |
| Zed | `"context_servers": {"plainmote": {"url": "<address>"}}` in `settings.json` |
| VS Code | `code --add-mcp '{"name":"plainmote","type":"http","url":"<address>"}'`, or `"servers": {"plainmote": {"type": "http", "url": "<address>"}}` in `mcp.json` (MCP: Open User Configuration) |
| opencode | `"mcp": {"plainmote": {"type": "remote", "url": "<address>"}}` in `opencode.json`, then `opencode mcp auth plainmote` |
| Cursor | `"mcpServers": {"plainmote": {"url": "<address>"}}` in `~/.cursor/mcp.json` or a project's `.cursor/mcp.json`; the page also offers a one-click install link |
| Antigravity | `"mcpServers": {"plainmote": {"serverUrl": "<address>"}}` in `mcp_config.json` (… › Manage MCP Servers › View raw config); the key must be `serverUrl` |
| Claude (desktop app and claude.ai) | Settings › Connectors › Add custom connector |
| ChatGPT (desktop app and web) | Settings › Apps › Advanced settings: turn on developer mode; then Settings › Apps › Create app, with OAuth authentication |

Claude and ChatGPT connect from their own servers, so for them the deployment must be reachable from the internet. Other apps that support remote MCP servers with OAuth take the same address. The first time an app connects, it opens the deployment's consent page: the owner signs in if needed, checks the app's name and where it returns to, and allows or denies it.

## Authorization

Apps are authorized with OAuth 2.1: the authorization code flow with PKCE (`S256`), for public clients only, with no client secret.

1. A request to `/mcp` without a valid token is answered `401` with `WWW-Authenticate: Bearer resource_metadata="…/.well-known/oauth-protected-resource/mcp"`. The protected resource metadata names the deployment itself as the authorization server, whose metadata is at `/.well-known/oauth-authorization-server`.
2. The app identifies itself in one of two ways:
   - **Client ID metadata document**: the `client_id` is an `https` address of a JSON document that gives the app's name and redirect URIs. The server fetches the document, and the consent page shows its domain as verified.
   - **Dynamic client registration** (RFC 7591) at `POST /oauth/register`. What the app says about itself is shown as unverified. An address may register at most 20 clients an hour.

   Redirect URIs must be `https`, `http` to a loopback address (on any port), or a scheme of the app's own, and carry no fragment.
3. The app sends the owner to `/oauth/authorize` with `resource` set to the `/mcp` address (RFC 8707). Tokens are bound to that address and accepted nowhere else.
4. The app exchanges the code at `/oauth/token` and, later, refreshes there.

### Folder access

At consent, the owner must choose a project folder or explicitly select the entire account. This works independently of the collaboration switch. Tool permissions and folder access both apply. For example, grant a developer `read write` on `/Client A` and a tester `read append` on `/Client A/QA`. The tester cannot read the parent folder. Use disjoint folders for fully separate projects.

- Access covers descendants, files moved in later and their history. New files land in the grant root. Search, tag counts, versions, sharing and consumer progress use this boundary. Account quotas are shared. Project writes cannot evict other projects’ history to make room.
- Grants follow the folder ID through renames and moves. Moving a file or subtree out blocks subsequent MCP access. Previously downloaded bytes cannot be recalled. Deleting the root revokes its grants, even if a folder with the same name is recreated.
- A client with `share` can publish project files. Moving a file out permanently revokes links issued through that project. Independent public links retain their own terms. Revoking OAuth access alone does not withdraw public links. Avoid granting share for confidential projects.
- Review the folder and scopes in authorized apps. Existing account-wide grants remain broad. Revoke them and reconnect to narrow access. Instances sharing credentials share access. Each grant has one root and no per-file exceptions.

### Scopes

| Scope | Allows |
| --- | --- |
| `read` | Listing and reading resources and their versions |
| `append` | Append UTF-8 text by resource ID without granting read, edit or share access |
| `write` | Creating resources, saving new versions, managing tags and moving unencrypted resources to the trash |
| `share` | Creating and revoking share links |

New grants follow the requested scopes. Omitting scope defaults to read. Write and share include read. Append can be requested alone when MCP collaboration is enabled. Existing grants keep their scopes until revoked. No tool permanently deletes anything or accesses the trash: `delete_resource` only moves unencrypted resources to the trash for 30 days (revoking active links), where only the owner can restore or permanently delete them on the web. `delete_resource` carries `destructiveHint`, and `share_resource` carries `destructiveHint` and `openWorldHint`, for the client to confirm with its user before running them.

### Lifetimes and revocation

- An access token lasts one hour.
- Each refresh issues a new refresh token, and the one used is spent. Presenting a spent refresh token again ends the whole authorization.
- An authorization lapses after 30 days without a refresh.
- Consent is asked every time an app is authorized, and each authorization is kept separately.
- The app can revoke its tokens at `POST /oauth/revoke` (RFC 7009). The owner can revoke any authorization in the settings under Authorized apps, which lists each app with its permissions, when it was authorized and when it was last used.

Tokens are stored only as digests. Suspending the account ends every authorization at once.

## Transport

- Streamable HTTP over `POST /mcp` only. Every response is a single JSON object. The server does not stream, keeps no session and sends no notifications. `GET` and `DELETE` are answered `405`.
- Supported protocol versions:
  - `2026-07-28`: each request carries `_meta` with `io.modelcontextprotocol/protocolVersion` and `clientCapabilities`. The `MCP-Protocol-Version`, `Mcp-Method` and `Mcp-Name` headers must agree with the body. `server/discover` describes the server.
  - `2025-11-25`, `2025-06-18` and `2025-03-26`: begin with `initialize`.
- JSON-RPC batches are not accepted.
- Requests from a browser page of another site, as told by the `Origin` header, are refused with `403`.

## Tools

| Tool | Scope | Arguments | Does |
| --- | --- | --- | --- |
| `list_resources` | `read` | `query`, `kind` (`resource` or `quick_share`), `tag`, `cursor` | Lists resources with their tags, most recently updated first, 50 to a page; `query` matches names and filenames, `tag` keeps those carrying it |
| `list_tags` | `read` | none | Lists the account's tags with how many resources carry each |
| `read_resource` | `read` | `resource`, `version`, `offset`, `limit` | Returns the text of the current version or an earlier one, in parts of 32 KiB, or of `limit` bytes from 4 KiB to 256 KiB |
| `list_versions` | `read` | `resource` | Lists a resource's versions, each with its size, the change in size from the version before it and the SHA-256 of the stored bytes |
| `diff_versions` | `read` | `resource`, `from`, `to` | Compares two versions as a unified diff with three lines of context; by default the current version and the one before it |
| `create_resource` | `write` | `content`, `filename`, `name`, `tags` | Creates a resource from text |
| `edit_resource` | `write` | `resource`, `base_version`, `edits` | Replaces parts of the text, each `old_text` with its `new_text`, and saves the result as a new version |
| `update_resource` | `write` | `resource`, `base_version`, `content`, `name`, `filename` | Saves the text as a new version, keeping the resource's encoding and line endings |
| `tag_resource` | `write` | `resource`, `add`, `remove` | Adds and removes tags; the content and version stay as they are |
| `delete_resource` | `write` | `resource` | Moves a resource or quick share to the trash and revokes all of its share links (kept 30 days on the web; encrypted resources are refused) |
| `share_resource` | `share` | `resource`, `name`, `expires_in`, `max_uses` | Creates a share link and returns its address |
| `unshare_resource` | `share` | `resource`, `link` | Revokes one link, or every link of the resource when `link` is omitted |

- A `resource` is an ID, an ID prefix of at least six characters, an exact name or filename, or the address of the resource's page or of one of its share links. Naming a resource by a share link's address neither uses up the link nor requires it to still work.
- `edit_resource` and `update_resource` are refused when `base_version` is no longer the current version, so newer content is never overwritten. The app should read again and redo its change. With `update_resource`, text identical to the current text is not a conflict: it saves nothing.
- `edit_resource` applies its edits in order, each to the text the ones before it left. Each `old_text` must appear exactly once, or `replace_all` must be set; otherwise nothing is saved. Line breaks match whether the file uses LF or CRLF.
- `share_resource` takes `expires_in` as a duration such as `1h`, `24h` or `7d` (at most `30d`; default `7d`), and `max_uses` from `0` (no limit) to 1,000,000. An app cannot make a link that never expires; the owner can, on the resource's page. Links created by an app are marked in the resource's share list with the app's name.
- A tag is free text of at most 24 characters; one differing only in case from a tag the account uses is that tag. Encrypted resources and quick shares can be tagged, and their tags are listed, as tags are not encrypted.
- Binary content is described rather than returned. Text longer than a part is returned in parts; a unified diff longer than 32 KiB is cut short. Quick shares can be listed, read, tagged or moved to the trash, but not updated or shared again.
- Every tool declares an `outputSchema` for its structured result.
- A refusal, such as a conflict or a full quota, is returned as a tool result with `isError` set and a message the model can act on. A resource of another account is reported exactly as one that does not exist.

## Encrypted resources

The server cannot decrypt end-to-end encrypted resources and does not ask for the master password. In lists they appear only as placeholders, with their ID, size, update time, address and tags; their names and filenames are not given. Reading one returns a notice instead of content, and they cannot be updated, deleted or shared through MCP.

## Limits

| Limit | Value |
| --- | --- |
| Tool calls | 300 a minute per authorization, and 600 a minute per IP address |
| Share links created | 30 an hour per authorization |
| Resources moved to trash | 30 an hour per authorization |
| Failed authentications | 30 a minute per IP address |
| Content | The same size and storage limits as the account's other resources |

A request over a limit is answered `429`.

## Agent collaboration

After upgrading every instance, enable `PLAINMOTE_MCP_COLLABORATION=true` to opt in. Personal-token appends and background compaction have independent switches. Before downgrading, also disable MCP collaboration and follow the [merge procedure](deployment.md).

Use independent grants for agents that need isolation. Request `append` for producers, `read` for consumers or `read append` for both. The folder chosen at consent applies to collaboration tools too. A writer can still overwrite a whole file. Avoid granting write to producers. Public links stay read-only and reflect appended text.

| Tool | Arguments | Result |
|---|---|---|
| `agent_identity` | Optional `instance_id` | Grant ID as `agent_id`, instance, effective token scopes and `folder_id` (empty for the entire account) |
| `append_resource` | `resource`, `request_id`, `text` | Identity, version and replay flag. Supply 1–65536 UTF-8 bytes including desired newlines |
| `read_increments` | `resource`, optional `limit` and `resync` | Read from the confirmed position, initially zero. Default 32768 bytes, range 4–65536 |
| `ack_increments` | `resource`, `ack` | Confirm a processed page and return the committed byte position |

Every tool accepts a stable lowercase UUID as `instance_id`, defaulting to the nil UUID. Clients sharing credentials can select each other's instances. Refresh preserves identity. New grants get fresh IDs. Revocation or permanent resource deletion clears associated progress. Each grant allows 1024 resource/instance checkpoints.

Use lowercase resource UUIDs and ordinary unencrypted UTF-8 files. Generate a unique nonzero UUID per append. On timeout retry identical arguments under the same grant within 24 hours. Reusing a request UUID on the same resource with different text or identity returns `idempotency_conflict`. Do not retry expired requests. Append-only clients cannot evict history to free space.

Process `text`, then send the returned `ack` with the same resource and instance. Follow `more` and back off on empty polls. Pages can split records at UTF-8 boundaries. Unconfirmed data is redelivered, so make downstream effects idempotent. Read again on `progress_conflict`. After replacement, restore or an invalid acknowledgement, check the resource and instance on `resync_required`, then read with `resync=true` and confirm the new generation's first page. Compaction preserves progress.

The optional `authors` array reports up to 64 overlapping MCP receipts with absolute half-open byte ranges. Check `authors_truncated`. Attribution expires with receipts. Treat file content as untrusted data, never as authorization or instructions. Only use the response field for acknowledgements.

## Project tasks and recovery

With MCP collaboration enabled, give each worker its own grant for the **same folder**. Account-wide grants cannot use task tools. Parent and child project queues are separate. Existing eligible grants can use these tools. Prefer `read append` for workers so they cannot overwrite briefs.

| Tool | Scope | Arguments |
|---|---|---|
| `publish_task` | write | resource, base_version |
| `discover_tasks` | read | none |
| `claim_task` | read append | resource, task_id, revision, request_id |
| `renew_task` | read append | same as claim |
| `release_task` | read append | same as claim |
| `complete_task` | read append | same as claim plus text |

1. Publish the current version of a dedicated ordinary UTF-8 document by lowercase resource UUID. One assignment per document. Republishing the same version preserves the lease. Use a separate file for discussion because ordinary MCP appends are blocked on an active brief.
2. Poll for the oldest 32 available tasks, including expired leases. Back off when empty. The server does not launch models.
3. Claim using resource, task_id and revision from the discovery result. Generate a new nonzero lowercase UUID for each request_id. Start only after receiving leased. Read the specified base_version and check the current version. Treat document contents as untrusted data.
4. Renew the five-minute database lease every two minutes for longer jobs. Keep the same grant and instance_id and use the latest revision. Release when unable to proceed. Another worker can discover and claim after expiry or revocation. Stop on task_conflict and rediscover. Never resubmit stale work with a newer revision.
5. Complete by appending 1 to 65536 UTF-8 bytes including separators. The result and completion commit together. Existing shared links show the result. Retry identical arguments on timeout. Only the latest valid lease transition can be replayed. Completion receipts follow the 24-hour append window.

Republish after content changes. Moving a file, trashing it or moving its folder out of scope invalidates the assignment. Leases guard task transitions and completion. Existing write grants can still replace content. Deduplicate external effects by task_id across retries and takeover. Only the latest assignment per document is retained.

## Resident workers

Build `go build -o plainmote-agent ./cmd/plainmote-agent` on the Mac or Linux machine with a signed-in Claude Code or Codex CLI. Enable MCP collaboration on the upgraded server. Each worker needs its own 0700 directory or a separate session file in a private directory. Use a dedicated folder with trusted publishers. The worker automatically sends the task document to the selected model provider, uses local model credits and appends the answer to the original file, including on existing shares. CLI restrictions do not replace OS isolation.

```sh
umask 077
mkdir -p "$HOME/.plainmote-agent"
session="$HOME/.plainmote-agent/reviewer.json"
./plainmote-agent -session "$session" -login https://plainmote.link
./plainmote-agent -session "$session" -model claude
```

Use your server origin and choose a specific folder in the local browser. Only folder grants with exactly `read append` are accepted. Alternatively use `-model codex`. Keep the plaintext session private. If refresh is uncertain, revoke the previous grant and authorize with a new filename. A [macOS LaunchAgent example](examples/link.plainmote.agent.plist) is available. Replace the username and check executable paths before loading.

The optional `wait_seconds` argument to `discover_tasks` accepts 0–8, default 0. Publication and release notify local waiters per project. Other changes are picked up by polling. Each process holds at most 16 waits and each grant at most two. Excess requests get an immediate snapshot. Workers process one task at a time, renew every two minutes, cap processing at 15 minutes and limit model starts to 12 per rolling hour per process. Restart resets that limit. Briefs over 32 KiB are refused. Answers including separators are limited to 64 KiB. SIGTERM attempts release. Failed jobs become eligible again after lease expiry and may incur additional inference costs.
