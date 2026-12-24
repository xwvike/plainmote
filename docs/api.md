# HTTP API

English | [简体中文](api.zh-CN.md)

The endpoints under `/api/v1/` serve scripts, CI pipelines, and custom HTTP clients. Authenticate with a personal access token (`pmt_…`) created directly under **Settings › Authorized apps** (`/account/devices`).

The API can list, read, create, update, tag, trash, inspect version history, manage share links, and make quick shares. Permanent deletion/restoration from trash, access history, and account settings remain web-only.

## Authentication

1. Open **Settings › Authorized apps** (`/account/devices`) and click **New token**.
2. Give the token a name, choose **Read only** (`read`) or **Read & write** (`write`), and pick an expiration (`30 days`, `90 days`, `1 year`, or `Never`).
3. Copy the `pmt_…` token shown once upon creation and send it in the `Authorization` header:

```bash
Authorization: Bearer pmt_…
```

- Tokens in query parameters or cookies are never accepted.
- A read-only token receives `403 read_only` from writing endpoints.
- Only a digest of each token is stored. Revoke any token at any time in **Settings › Authorized apps**, or revoke the current token with `DELETE /api/v1/token`.

## Conventions

- JSON is the default. `GET` and `PUT` on `/api/v1/resources/{id}/content` transfer raw bytes. Resource and quick share creation also accept `multipart/form-data`. The optional `POST /api/v1/resources/{id}/appends` accepts raw UTF-8 text. Times use RFC 3339 in UTC and sizes are in bytes.
- Every response carries `X-PlainMote-Version`. No CORS headers are sent.
- Errors return `{"error": "<code>", "message": "<detail>"}`.

### Rate limits

| Subject | Limit | On limit |
| --- | --- | --- |
| Authentication failures | 30 / minute per IP | `429 rate_limited` |
| Authenticated requests | 300 / minute per token | `429 rate_limited` |
| Share link creation | 60 / hour per token | `429 rate_limited` |
| Resource deletions (trash) | 60 / hour per token | `429 rate_limited` |

## Endpoints

| Method | Path | Scope | Purpose |
| --- | --- | --- | --- |
| `GET` | `/api/v1/resources` | `read` | List resources (`?q=`, `?tag=`, `?kind=resource\|quick_share`, `?ref=`) |
| `POST` | `/api/v1/resources` | `write` | Create a resource (JSON or `multipart/form-data`) |
| `GET` | `/api/v1/resources/{id}` | `read` | Get resource details |
| `PATCH` | `/api/v1/resources/{id}` | `write` | Update `name`, `filename`, or `tags` |
| `DELETE` | `/api/v1/resources/{id}` | `write` | Move resource to trash & revoke its share links |
| `POST` | `/api/v1/resources/{id}/appends` | `write` | Append raw UTF-8 text (optional) |
| `GET` | `/api/v1/resources/{id}/increments` | `read` | Resume by cursor (optional) |
| `GET` | `/api/v1/resources/{id}/content` | `read` | Read raw bytes (optional `?version=N`) |
| `PUT` | `/api/v1/resources/{id}/content` | `write` | Save new version from raw body (optional `If-Match`) |
| `GET` | `/api/v1/resources/{id}/versions` | `read` | List current and earlier versions |
| `GET` | `/api/v1/resources/{id}/links` | `read` | List active share links |
| `POST` | `/api/v1/resources/{id}/links` | `write` | Create a share link |
| `DELETE` | `/api/v1/resources/{id}/links/{link_id}` | `write` | Revoke a share link |
| `PATCH` | `/api/v1/resources/{id}/tags` | `write` | Incrementally add/remove tags |
| `GET` | `/api/v1/tags` | `read` | List account tags with counts |
| `POST` | `/api/v1/quick-shares` | `write` | Create a quick share when enabled (JSON or `multipart/form-data`) |
| `GET` | `/api/v1/me` | `read` | Current account & token info |
| `DELETE` | `/api/v1/token` | `read` | Revoke the current token |

## Examples

```bash
TOKEN=pmt_…
API=https://plainmote.link/api/v1

# List resources
curl -fsS -H "Authorization: Bearer $TOKEN" "$API/resources?q=nginx"

# Create a resource with JSON
curl -fsS -X POST "$API/resources" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"filename":"nginx.conf","content":"listen 80;\n","tags":["prod"]}'

# Or upload a binary file with multipart/form-data
curl -fsS -H "Authorization: Bearer $TOKEN" \
  -F name=app.log -F filename=app.log -F content=@app.log "$API/resources"

# Read raw content (add ?version=1 for history)
curl -fsS -o nginx.conf -H "Authorization: Bearer $TOKEN" "$API/resources/$ID/content"

# Save a new version (If-Match is optional; pass "v1" to guard against conflicts)
curl -fsS -X PUT -H "Authorization: Bearer $TOKEN" \
  --data-binary @nginx.conf "$API/resources/$ID/content"

# Rename or replace tags
curl -fsS -X PATCH "$API/resources/$ID" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"name":"Production Nginx","tags":["prod","edge"]}'

# Create a share link (omit expires_in for never-expiring)
curl -fsS -X POST "$API/resources/$ID/links" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"name":"edge-node-1","expires_in":"30d","max_uses":0}'

# Revoke a share link
curl -fsS -X DELETE -H "Authorization: Bearer $TOKEN" "$API/resources/$ID/links/$LINK_ID"

# Move resource to trash (30-day retention)
curl -fsS -X DELETE -H "Authorization: Bearer $TOKEN" "$API/resources/$ID"
```

## Reading share links

The share URL is the credential. No personal token is required. `GET` returns file bytes, including ciphertext for end-to-end encrypted files. The same URL serves the latest content after an update. `HEAD` returns headers only. Use `ETag` with `If-None-Match` to check for changes. Successful `HEAD` requests and `304 Not Modified` responses count toward the use limit.

## Writing text through a share URL

Links default to read-only. Changing access in share settings keeps the address and affects all existing recipients. Only regular unencrypted UTF-8 text with a recognized text extension or no extension qualifies. Quick shares and binary files stay read-only. Replacing text with binary content removes write access even after restoring text. Read-only personal tokens cannot list writable URLs.

Browsers and curl always get the original text. Writable responses include `X-PlainMote-Permission` and `X-PlainMote-Revision`. Use a non-browser client such as curl to write. Reads and successful writes each spend one use. Append receipt replays spend none. Each IP and link allows 60 write attempts per minute.

- Append permits `curl --data-binary @entry.txt "$URL"`. POST accepts 1–65536 bytes. Each entry starts on a new line with a separator, server UTC time, a short link reference and a recognized client name when available. The submitted body follows unchanged. A link reference and a client name inferred from request headers do not authenticate a person. The header becomes part of the file, counts toward storage and may invalidate structured formats such as JSON. Each unkeyed request appends again. Retry within 24 hours with the same URL, UUID and bytes. Different bytes under the same key return 409.
- Optionally send `X-PlainMote-Author: build-server` on POST. All readers can see this self-reported name in a Markdown quote with the timestamp. It does not authenticate the writer. Use 1–48 characters starting with a Unicode letter or number. Spaces, dots, underscores and hyphens are also allowed after the first character. Retry with the same name or the key will conflict (409).
- Edit also permits `curl -T note.md "$URL"`. PUT replaces the entire body with nonempty text. Unconditional uploads can overwrite intervening changes. Use the original ETag as shown below for shared editing. On 412 keep your draft, fetch a separate copy and merge. The document limit is the smaller of the configured limit and 10 MiB.

```sh
KEY=$(uuidgen)
curl -fsS -H "X-PlainMote-Author: build-server" -H "Idempotency-Key: $KEY" --data-binary @entry.txt "$URL"
curl -fsS --etag-save note.etag -o note.md "$URL" &&
  "${EDITOR:-vi}" note.md &&
  curl -fsS -H "If-Match: $(cat note.etag)" -T note.md "$URL"
```

## Append and resume (off by default)

Upgrade every instance before enabling `PLAINMOTE_APPEND_API=true`. Only ordinary unencrypted UTF-8 text is eligible. Quick shares are excluded. Link permissions are independent of this switch. A personal write token retains full write access. Do not distribute one as an append-only credential.

- POST raw text, 1 to 65536 bytes. No newline is added. Use a fresh UUID in `Idempotency-Key` for each new append. Retry with the same resource, UUID and bytes within 24 hours. The response contains `version`, total bytes after the append in `end`, and `replayed`. Retries return the original result even after replacement. Different bytes under the same key return 409 idempotency_conflict. Do not retry after receipt expiry.
- GET starts at the beginning. Each reader saves its own `cursor` after processing the response and passes it back as `?cursor=...`. The byte `limit` is 4 to 65536, default 32768. Responses include `text`, `version`, `cursor` and `more`. Pages may split records but preserve UTF-8 characters. An empty result at the end keeps the cursor valid. Replacement, restore or invalid cursors return 409 resync_required. Restart from the beginning.
- Each append advances the version. Full replacements create history snapshots. Intermediate append revisions are not individually downloadable. The full SHA-256 may be empty pending consolidation. Use If-Match when replacing content to protect against concurrent appends.

```sh
KEY=$(uuidgen)
curl -fsS -H "Authorization: Bearer $TOKEN" -H "Idempotency-Key: $KEY" \
  --data-binary @entry.txt "$API/resources/$ID/appends"
curl -fsS -H "Authorization: Bearer $TOKEN" "$API/resources/$ID/increments?limit=4096"
```
