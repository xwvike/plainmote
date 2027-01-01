<p align="center">
  <img src="docs/logo.png" alt="PlainMote" width="160" height="160">
</p>

# PlainMote

English | [简体中文](README.zh-CN.md)

[![Listed on mcpservers.org](https://mcpservers.org/badge.svg)](https://mcpservers.org/servers/xwvike/plainmote) [![PlainMote MCP connector](https://glama.ai/mcp/connectors/io.github.xwvike/plainmote/badges/score.svg)](https://glama.ai/mcp/connectors/io.github.xwvike/plainmote)

PlainMote is a self-hosted file manager for sharing files with people and machines. Organize files, edit configs and compare versions in your browser. Give each recipient a separate link or connect an AI app over MCP to manage your files.

[Try PlainMote](https://plainmote.link/) · [Self-hosting guide](docs/deployment.md) · [Connect an AI app](docs/mcp.md)

https://github.com/user-attachments/assets/963ea55f-2100-4154-888d-4066f0ff5e57

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/files-dark.png">
  <img src="docs/screenshots/files-light.png" alt="My resources showing folders, configs, logs and notes in a grid with tag filters on the left">
</picture>

## Organize and edit files

Search by name or filename, filter by tag, and switch between grid and list views. Drag files into folders or right-click a file to share it, review its history or move it.

The editor highlights common configuration formats and logs. It recognizes UTF-8, GB18030, Shift_JIS and other encodings, preserving the original encoding and line endings when you save. Preview images, audio and video in the browser.

The interface supports English, Simplified Chinese, Traditional Chinese, Japanese, French and German, with light and dark themes.

## One file, separate links

Give two servers and the QA team their own links to `staging.yaml`. When you update the config, all three can fetch the new content at their existing addresses. Once testing ends, revoke the team's link and leave both servers running.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/share-links-dark.png">
  <img src="docs/screenshots/share-links-light.png" alt="Share settings for the QA team with read-only access for 30 days and unlimited uses">
</picture>

- New links for regular files in the web app default to read-only access for 30 days with unlimited uses. For eligible unencrypted UTF-8 text, you can [allow appends or edits](docs/share-links.md). Changes take effect immediately for everyone who has that link.
- Only the owner can see the time, result, source IP and client for each visit. Records are kept for 30 days by default. Scripts can check for updates with `ETag`. Successful `HEAD` requests and `304` responses count toward the use limit.

## Compare and restore versions

Review changes line by line, restore an earlier version or save a separate copy.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/versions-dark.png">
  <img src="docs/screenshots/versions-light.png" alt="Line diff between v1 and v2 of staging.yaml showing changes to replicas, timeout, retries and logging">
</picture>

Earlier versions are kept until deleted and do not consume storage quota. Only the current file size counts. With [D2](docs/d2.md) enabled, each successful text append also leaves a readable version. Older files can have gaps.

Moving a file to Trash revokes its links immediately. The file still counts toward your quota. Restore it within 30 days or permanently delete it to free up space. Restoring a file leaves its old links revoked.

## Connect an AI app over MCP

Choose your app under **Developers › MCP Server**, follow the setup steps and authorize it in your browser. Then try a request like this one.

> Compare the last two versions of staging.yaml and explain how the retry policy changed. Save the findings as a Markdown note in the Notes folder.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/mcp-dark.png">
  <img src="docs/screenshots/mcp-light.png" alt="MCP Server setup guides for Codex, OpenCode, Claude, ChatGPT and other apps">
</picture>

Apps can create and move folders, edit text, manage tags, and create or revoke share links. Links created over MCP expire after 7 days by default, with a maximum of 30 days. Operators can also enable appends and incremental reads so apps can resume reading logs from their last confirmed position.

**Only authorize apps you trust.** New connections grant access to all enabled tools across your account, including files you add later. Plaintext an app reads goes to the app and its model provider. Apps can move files to Trash but cannot manage Trash, permanently delete files or read the plaintext of end-to-end encrypted files.

Grants do not expire from inactivity. Revoke a connection under **Settings › Authorized apps** and revoke any existing share links separately. See [MCP setup and permissions](docs/mcp.md).

## Quick share (optional)

To send a log, paste text or upload a file on the home page without signing in. The read-only link lasts from 10 minutes to 30 days. If you create a quick share while signed in, you can keep it as a regular file before it expires.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/quick-share-dark.png">
  <img src="docs/screenshots/quick-share-light.png" alt="Quick share editor highlighting log levels and fields in gateway.log with a one-hour lifetime selected">
</picture>

Quick share is off by default on self-hosted deployments. Set `PLAINMOTE_ANONYMOUS=true` to accept anonymous uploads on the home page and at `/paste`. You can also use curl. A successful upload returns the share URL on one line.

```bash
tail -n 200 app.log | curl -fsS -F 'content=<-' https://plainmote.link/paste
curl -fsS --data-binary @app.log 'https://plainmote.link/paste?ttl=1d&filename=app.log'
```

Set `ttl` to `10m`, `1h`, `1d`, `7d` or `30d`. See [Share links and curl](docs/share-links.md) for more examples.

## Security and privacy

- **Keep share URLs private.** Anyone with a link can use it. The server stores a digest and an encrypted copy of each share token. It stores only digests of MCP tokens.
- PlainMote prevents browsers from running shared HTML, scripts and SVG files as web pages.
- Set a master password to enable **end-to-end encryption** for individual files or quick shares in the browser. The server stores encrypted content, but tags, sizes and access history remain visible. Losing both the master password and recovery key makes recovery impossible. For sensitive content, share the full link with its key and avoid relying on the four-character code alone. See the [encryption design and threat model](docs/encryption.md).

## Self-hosting

PlainMote is a single stateless Go service. It needs PostgreSQL, S3-compatible object storage (such as Cloudflare R2 or RustFS), and GitHub or Google OAuth for sign-in. The image `ghcr.io/xwvike/plainmote` is built for amd64 and arm64, and the server needs only `compose.yaml` and `.env`:

```bash
cp .env.example .env    # fill in the image version, database, object storage, OAuth and keys
docker compose up -d
```

Environment variables, external services, the public entry point, upgrades and backups are in the [deployment guide](docs/deployment.md).

- **Administration**: there are no admin pages in the service, only an admin API protected by Ed25519 signatures and the `cmd/plainmote-admin` CLI. See the [administration guide](docs/admin.md).
- **Legal pages**: with `PLAINMOTE_CONTACT_EMAIL` set, the service serves an about page, a privacy policy, terms of service and a contact page. They describe the reference deployment: **review and adapt them to your law and your own operation** (`internal/web/templates/legal_*.html`).

## Documentation

- [Deployment](docs/deployment.md): the image, external services, environment variables, the public entry point, upgrades and backups
- [Administration](docs/admin.md): what administration covers, setup and the admin API
- [Share links and curl](docs/share-links.md) covers reading, appending, editing and quick shares.
- [MCP server](docs/mcp.md): connecting AI apps, authorization, tools and limits
- [End-to-end encryption](docs/encryption.md): keys, formats, flows and the threat model

## Development

```bash
docker compose -f compose.dev.yaml up --build
```

The application is at `http://localhost:8964` and the RustFS console at `http://localhost:9001/rustfs/console/` (user `plainmote`, password `plainmote-secret`). The development stack enables local sign-in by default, so you can try it without OAuth credentials. Use `PLAINMOTE_DEV_LOGIN` only with an HTTP loopback origin.

Running the tests:

```bash
docker compose -f compose.dev.yaml up -d postgres
PLAINMOTE_TEST_DATABASE_URL='postgres://plainmote:plainmote@127.0.0.1:54329/plainmote?sslmode=disable' go test ./...
go vet ./...
node tools/e2ee/e2ee_test.mjs
npm --prefix tools/codemirror test
```

With Node.js installed, `go test` also runs the browser's encryption, comparison and export modules; without it those tests are skipped. The editor's dependencies are committed as a bundle and never loaded from a CDN; rebuild it with `tools/codemirror/build.sh`. Regular builds do not need Node.js.

```text
cmd/plainmote/       service entry point
cmd/plainmote-admin/ admin key generation and request signing
internal/app/        service assembly and HTTP lifecycle
internal/auth/       GitHub OAuth and Google OpenID Connect
internal/blob/       S3-compatible object storage
internal/config/     environment parsing and validation
internal/linediff/   line diff for version pages and MCP
internal/store/      PostgreSQL schema and business rules
internal/upstream/   fetching MCP client metadata documents from public addresses
internal/web/        routes, pages, static assets and public delivery
tools/               editor bundle and encryption tests
docs/                deployment, administration, share links, MCP guides and screenshots
```

## License

Copyright (C) 2026 xwvike

Released under the [GNU Affero General Public License v3.0](LICENSE): anyone who modifies the project and offers it to others over a network must make the modified source available to those users.

Licenses of third-party components (CodeMirror and others, MIT; jschardet, LGPL-2.1) are listed in [`tools/codemirror/NOTICE.md`](tools/codemirror/NOTICE.md).
