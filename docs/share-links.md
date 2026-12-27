# Using curl with share links

[简体中文](share-links.zh-CN.md) · [MCP apps](mcp.md)

When you create a link for a regular file in the web app, it defaults to read-only access for 30 days with unlimited uses. You can change the expiry, use limit and permissions in share settings. Give each recipient or script a separate link so you can revoke it individually. Set `URL` to the share address in your local environment. Keep it out of public logs and source code.

With D2, an append through a link retains the previous version, including earlier attribution and text. A share link grants access only to current content. Revoking a link does not remove history.

## Reading share links

The share URL is the credential. `GET` returns file bytes, including ciphertext for end-to-end encrypted files. The same URL serves the latest content after an update. `HEAD` returns headers only. Use `ETag` with `If-None-Match` to check for changes. Successful `HEAD` requests and `304 Not Modified` responses count toward the use limit.

```sh
curl -fsS -o file.txt "$URL"
```

## Writing text through a share URL

Links default to read-only. Changing access in share settings keeps the address and affects all existing recipients. Only regular unencrypted UTF-8 text with a recognized text extension or no extension qualifies. Quick shares and binary files stay read-only. Replacing text with binary content removes write access even after restoring text.

Browsers and curl always get the original text. Writable responses include `X-PlainMote-Permission` and `X-PlainMote-Revision`. Use a non-browser client such as curl to write. Reads and successful writes each spend one use. Append receipt replays spend none. Each IP and link allows 60 write attempts per minute.

- Append permits `curl --data-binary @entry.txt "$URL"`. POST accepts 1–65536 bytes. Each entry starts on a new line with a separator, server UTC time, a short link reference and a recognized client name when available. The submitted body follows unchanged. A link reference and a client name inferred from request headers do not authenticate a person. The header becomes part of the file, counts toward storage and may invalidate structured formats such as JSON. Each unkeyed request appends again. Retry within 24 hours with the same URL, UUID and bytes. Different bytes under the same key return 409.
- Optionally send `X-PlainMote-Author: build-server` on POST. All readers can see this self-reported name in a Markdown quote with the timestamp. It does not authenticate the writer. Use 1–48 characters starting with a Unicode letter or number. Spaces, dots, underscores and hyphens are also allowed after the first character. Retry with the same name or the key will conflict (409).
- Edit also permits `curl -T note.md "$URL"`. PUT replaces the entire body with nonempty text. Unconditional uploads can overwrite intervening changes. Use the original ETag as shown below for shared editing. On 412 keep your draft, fetch a separate copy and merge. The document limit is the smaller of the configured limit and 10 MiB.

```sh
KEY=$(uuidgen)
curl -fsS -H "X-PlainMote-Author: build-server" -H "Idempotency-Key: $KEY" --data-binary @entry.txt "$URL"
curl -fsS --etag-save note.etag -o note.md "$URL" &&
  "${EDITOR:-vi}" note.md &&
  etag=$(cat note.etag) && test -n "$etag" &&
  curl -fsS -H "If-Match: $etag" -T note.md "$URL"
```

## Quick shares

If anonymous quick shares are enabled, set `BASE` to the site address and run the following command. A successful upload returns a temporary read-only link.

```sh
curl -fsS -F content=@app.log "$BASE/paste"
```
