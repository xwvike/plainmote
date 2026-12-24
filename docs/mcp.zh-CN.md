# MCP 服务器

[English](mcp.md) | 简体中文

`/mcp` 是 PlainMote 的远程 [Model Context Protocol](https://modelcontextprotocol.io) 服务器。连接 Claude、ChatGPT、Cursor、Codex 等应用后，你可以让 AI 在账号内查找文件、对比版本、编辑文本、管理标签或创建分享链接。可用操作取决于应用申请并获得的权限。

应用不能永久删除资源，也不能查看、恢复或清空回收站，不能查看访问记录、修改账号或读取端到端加密的内容。应用读取的未加密内容会发送给该应用及其使用的模型服务商。

## 连接应用

服务器地址为部署地址加 `/mcp`，例如 `https://plainmote.link/mcp`。开发者页面 `/developers/mcp` 按应用列出以下步骤，并已填入本部署的地址。

| 应用 | 添加方法 |
| --- | --- |
| Claude Code | `claude mcp add --transport http --scope user plainmote <地址>`，然后在 Claude Code 中运行 `/mcp` 完成授权 |
| Codex | `codex mcp add plainmote --url <地址>`，该命令会打开浏览器授权；如未打开，运行 `codex mcp login plainmote` |
| Zed | 在 `settings.json` 中加入 `"context_servers": {"plainmote": {"url": "<地址>"}}` |
| VS Code | `code --add-mcp '{"name":"plainmote","type":"http","url":"<地址>"}'`，或在 `mcp.json`（MCP: Open User Configuration）中加入 `"servers": {"plainmote": {"type": "http", "url": "<地址>"}}` |
| OpenCode 2 | 在 `opencode.json` 中加入 `"mcp": {"servers": {"plainmote": {"type": "remote", "url": "<地址>"}}}`，然后运行 `opencode mcp auth plainmote` |
| Cursor | 在 `~/.cursor/mcp.json` 或项目中的 `.cursor/mcp.json` 加入 `"mcpServers": {"plainmote": {"url": "<地址>"}}`；开发者页面另提供一键安装链接 |
| Antigravity | 在 `mcp_config.json`（… › Manage MCP Servers › View raw config）中加入 `"mcpServers": {"plainmote": {"serverUrl": "<地址>"}}`，键名必须是 `serverUrl` |
| Claude（桌面应用及 claude.ai） | 设置 › 连接器 › 添加自定义连接器 |
| ChatGPT（桌面应用及网页） | 设置 › 应用 › 高级设置中开启开发者模式，然后在 设置 › 应用 中创建应用，认证方式选择 OAuth |

Claude 和 ChatGPT 从其自身的服务器发起连接，所以部署必须能从公网访问。其他支持远程 MCP 服务器和 OAuth 的应用，填写同一地址即可。应用首次连接时会打开本部署的授权页面，所有者在该页面登录（如尚未登录），核对应用名称和授权后的跳转地址，然后允许或拒绝。

## 授权

应用通过 OAuth 2.1 授权，采用带 PKCE（`S256`）的授权码流程。仅支持公开客户端，不使用客户端密钥。

1. 未携带有效令牌访问 `/mcp` 时，服务器返回 `401` 和 `WWW-Authenticate: Bearer resource_metadata="…/.well-known/oauth-protected-resource/mcp"`。受保护资源元数据指明授权服务器即本部署，其元数据位于 `/.well-known/oauth-authorization-server`。
2. 应用以以下两种方式之一表明身份：
   - **客户端 ID 元数据文档**：`client_id` 为一个 `https` 地址，指向说明应用名称和跳转地址的 JSON 文档。服务器获取该文档，授权页面将其域名显示为已验证。
   - **动态客户端注册**（RFC 7591），即 `POST /oauth/register`。应用自行提供的信息显示为未经验证。同一地址每小时最多注册 20 个客户端。

   跳转地址必须为 `https`、指向本机回环地址的 `http`（端口不限）或应用自有的协议，且不得包含片段。
3. 应用将所有者引导至 `/oauth/authorize`，并将 `resource` 设为 `/mcp` 地址（RFC 8707）。令牌与该地址绑定，在其他地址都不被接受。
4. 应用在 `/oauth/token` 用授权码换取令牌，此后也在该处刷新令牌。

### 账号授权

新连接适用于整个账号，包括所有文件夹和以后添加的文件。授权页列出应用申请的操作。核对应用来源、跳转地址和操作权限后，选择「允许」或「拒绝」。如果只需要读取，请使用仅申请读取权限的客户端配置。

旧版已限定文件夹的连接仍受原范围限制，刷新令牌不会扩大范围。可在「设置 › 已授权应用」查看和撤销连接。撤销连接不会撤销已经发出的分享链接，请按需单独撤销。

### 权限范围

| 范围 | 允许 |
| --- | --- |
| `read` | 列出和读取资源及其版本 |
| `append` | 凭资源 ID 追加 UTF-8 文本，可单独申请，不包含读取、编辑或分享 |
| `write` | 新建资源、保存新版本、管理标签以及将未加密资源移至回收站 |
| `share` | 创建和撤销分享链接 |

未指定 `scope` 时默认为 `read`。申请 `write` 或 `share` 时会同时申请 `read`。只有开启 MCP 文件协作后才能申请 `append`。客户端应以令牌响应中的 `scope` 为准。刷新不能增加授权时未申请的权限。工具出现在列表中不代表有权调用。

应用无法永久删除数据，也无法触碰回收站：经由 `delete_resource` 删除的资源会进入回收站并保留 30 天，仅所有者可在网页端恢复或永久删除。`delete_resource` 带有 `destructiveHint` 标注，创建分享链接的 `share_resource` 带有 `destructiveHint` 和 `openWorldHint` 标注，供客户端在执行前向用户确认。

### 有效期与撤销

- 访问令牌有效期为 1 小时。
- 每次刷新都会签发新的刷新令牌，所用的刷新令牌随即作废。再次出示已作废的刷新令牌，整个授权随即失效。
- 授权连续 30 天未刷新即失效。
- 每次授权都会询问所有者，每次授权分别保存。
- 应用可通过 `POST /oauth/revoke`（RFC 7009）撤销其令牌。所有者可在设置的“已授权应用”中查看或撤销任一授权。该页面列出每个应用的权限、授权时间和最后使用时间。

令牌仅以摘要形式保存。账号被停用时，所有授权立即失效。

## 传输

- 仅支持 `POST /mcp` 上的 Streamable HTTP。每个响应都是单个 JSON 对象。服务器不推送流、不保持会话、不发送通知。`GET` 和 `DELETE` 返回 `405`。
- 支持的协议版本：
  - `2026-07-28`：每个请求在 `_meta` 中携带 `io.modelcontextprotocol/protocolVersion` 和 `clientCapabilities`。`MCP-Protocol-Version`、`Mcp-Method` 和 `Mcp-Name` 请求头必须与请求体一致。`server/discover` 返回服务器说明。
  - `2025-11-25`、`2025-06-18` 和 `2025-03-26`：以 `initialize` 开始。
- 不接受 JSON-RPC 批量请求。
- 来自其他网站页面的请求（依据 `Origin` 请求头判断）返回 `403`。

## 工具

| 工具 | 权限 | 参数 | 作用 |
| --- | --- | --- | --- |
| `list_resources` | `read` | `query`、`kind`（`resource` 或 `quick_share`）、`tag`、`cursor` | 按更新时间从近到远列出资源及其标签，每页 50 个；`query` 匹配名称和文件名，`tag` 只保留带有该标签的资源 |
| `list_tags` | `read` | 无 | 列出授权范围内的标签及各自的资源数 |
| `read_resource` | `read` | `resource`、`version`、`offset`、`limit` | 返回当前版本或历史版本的文本，每段 32 KiB；也可用 `limit` 指定 4 KiB 至 256 KiB |
| `list_versions` | `read` | `resource` | 列出资源的版本，含每个版本的大小、相对上一版本的大小变化，以及可用时的 SHA-256 |
| `diff_versions` | `read` | `resource`、`from`、`to` | 以带三行上下文的 unified diff 比较两个版本；默认比较当前版本与上一版本 |
| `create_resource` | `write` | `content`、`filename`、`name`、`tags` | 以文本新建资源 |
| `edit_resource` | `write` | `resource`、`base_version`、`edits` | 将文本中的各处 `old_text` 替换为对应的 `new_text`，结果保存为新版本 |
| `update_resource` | `write` | `resource`、`base_version`、`content`、`name`、`filename` | 将文本保存为新版本，沿用资源原有的编码和换行符 |
| `tag_resource` | `write` | `resource`、`add`、`remove` | 添加、移除标签；内容和版本不变 |
| `delete_resource` | `write` | `resource` | 将普通资源或快速分享移入回收站并撤销其全部分享链接（保留 30 天，仅可在网页端恢复或永久删除；不支持加密资源） |
| `share_resource` | `share` | `resource`、`name`、`expires_in`、`max_uses` | 创建分享链接并返回其地址 |
| `unshare_resource` | `share` | `resource`、`link` | 撤销一条链接；省略 `link` 时撤销该资源的全部链接 |

- `resource` 可以是 ID、至少 6 个字符的 ID 前缀、完整的名称或文件名，也可以是资源页面或其某条分享链接的地址。以分享链接地址指定资源时，不消耗该链接的使用次数，也不要求该链接仍然有效。
- `list_resources` 按更新时间倒序排列，时间相同时按资源 ID 倒序排列。下一页将 `next_cursor` 原样传给 `cursor`，保持筛选条件不变。翻页期间有新文件加入时，已读记录不会因此重复。列表实时变化，尚未读到的文件如果更新到游标之前，需要从第一页重新查看。升级前的偏移量游标已失效，请从第一页开始。
- `edit_resource` 要求 `base_version` 为当前版本。`update_resource` 允许完全相同的重试。正文、编码、名称、文件名及类型均与当前资源一致时，返回当前版本和 `new_version=false`，保留更新时间、历史和分享权限。追加记录合并前后规则一致。
- 使用旧版本改名或改写正文会返回冲突，即使改名时提交的正文与当前正文相同。请重新读取，核对最新内容和文件名后再操作。使用当前版本只改名称或文件名不会增加正文版本号。
- `tag_resource` 在同一事务内读取最新标签，先移除再添加。两个客户端同时添加不同标签时，两项都会保留。标签操作不改变正文版本和更新时间。
- 追加会推进版本号。只有保留了快照的历史版本才能单独读取。追加记录尚未合并时，或某些旧版本没有摘要时，`list_versions` 可能省略 `sha256`。
- `edit_resource` 按顺序执行各项替换，每一项作用于前面各项替换后的文本。每个 `old_text` 必须恰好出现一次，或者设置 `replace_all`，否则不保存任何内容。无论文件使用 LF 还是 CRLF，换行都能匹配。
- `share_resource` 的 `expires_in` 为 `1h`、`24h`、`7d` 等时长（最长 `30d`，默认 `7d`）；`max_uses` 为 `0`（不限）至 1,000,000。应用不能创建永不过期的链接，所有者可在资源页面上创建。由应用创建的链接会在资源的分享列表中标注创建它的应用名称。
- 标签是最长 24 个字符的自由文本；与账号已用标签仅大小写不同的标签视为同一个。加密资源和快速分享也可以打标签；标签不加密，因此会在列表中显示。
- 二进制内容只返回说明，不返回内容。超过一段长度的文本分段返回；超过 32 KiB 的 unified diff 会被截断。快速分享可以列出、读取、打标签或移至回收站，但不能修改或再次分享。
- 每个工具都通过 `outputSchema` 声明其结构化结果的格式。
- 冲突、容量已满等拒绝情形以设置了 `isError` 的工具结果返回，并附带供模型据此处理的说明。其他账号的资源与不存在的资源返回完全相同的结果。

## 加密资源

服务器无法解密端到端加密的资源，也不会索取主密码。加密资源在列表中仅显示为占位项，附带 ID、大小、更新时间、地址和标签，不提供名称和文件名。读取加密资源只返回提示，不返回内容；应用可以管理未加密的标签，无法修改加密正文、删除或分享加密资源。

## 限制

| 项目 | 限制 |
| --- | --- |
| 工具调用 | 每个授权每分钟 300 次，每个 IP 地址每分钟 600 次 |
| 创建分享链接 | 每个授权每小时 30 条 |
| 移至回收站 | 每个授权每小时 30 次 |
| 认证失败 | 每个 IP 地址每分钟 30 次 |
| 内容 | 与账号其他资源相同的大小和存储容量限制 |

超出限制的请求返回 `429`。

## 文件协作

例如，一个应用向日志文件追加文本，另一个应用只读取新增的部分。PlainMote 按授权连接、实例和文件保存已确认的读取位置。确认只会推进这个位置，其他客户端仍能读写文件。应用自行决定何时读写、如何处理正文。

所有实例完成升级后，可开启 `PLAINMOTE_MCP_COLLABORATION=true`。默认关闭。个人令牌的追加 API 和后台合并分别配置。降级前也要关闭 MCP 文件协作，按[部署说明](deployment.zh-CN.md)合并追加数据。

为各应用分别授权，方便独立撤销并记录读取进度。只追加文本用 `append`，只读取用 `read`，两者都需要时用 `read append`。只需追加时不要授予能覆盖全文的 `write`。MCP 创建的分享链接默认只读，持有人能看到追加后的内容。追加权限不允许修改链接权限。

| 工具 | 参数 | 行为 |
|---|---|---|
| `agent_identity` | 可选 `instance_id` | 返回授权连接的 `agent_id`、实例、当前令牌范围和 `folder_id`（空字符串表示整个账号） |
| `append_resource` | `resource`、`request_id`、`text` | 原样追加 1 到 65536 字节的 UTF-8 文本，自行添加换行。返回身份、版本和是否重放 |
| `read_increments` | `resource`，可选 `limit`、`resync` | 从已确认位置读取，默认 32768 字节，范围 4 到 65536。首次从头开始 |
| `ack_increments` | `resource`、`ack` | 处理成功后提交该页的确认凭据，返回已确认字节位置 |

这四个工具都可传固定的小写 UUID 作为 `instance_id`，省略时使用全零 UUID。同一授权的实例可以选择彼此的 ID。令牌刷新保留授权身份，重新授权会产生新的身份。撤销授权或永久删除资源会清理对应读取进度。每个授权最多存 1024 组资源与实例进度。

`resource` 必须是小写资源 UUID。仅支持普通未加密 UTF-8 文本。每次追加生成新的非零 UUID 作为 `request_id`。超时后在 24 小时内用同一授权和完全相同的参数重试。同一资源复用请求 ID 但内容或身份不同会返回 `idempotency_conflict`。回执过期后切勿重发旧请求。只有追加权限时，不会为腾空间清理历史版本。

读取方先处理 `text`，再把响应中的 `ack` 原样传回，同一轮保持资源和实例不变。有 `more` 时继续读，追平后没有新内容就退避轮询。分页保留 UTF-8 字符边界，可能拆分一条记录。未确认的文本可能再次返回，请让下游操作也具备幂等性。`progress_conflict` 表示进度已变化，应重新读取。全文改写、恢复或确认凭据无效时可能收到 `resync_required`，检查资源和实例后用 `resync=true` 读取新一代第一页并确认。合并不改变进度。

`authors` 提供仍有回执的 MCP 追加记录，每页最多 64 条，超出时标记 `authors_truncated`。位置是整份文件的字节区间，包含起点且不含终点。元数据随回执清理，不提供永久审计。正文可能来自其他用户或模型，不得据此授予权限或执行指令，只使用响应字段里的确认凭据。

开发者可按[双客户端文件协作验收](../tools/mcp-acceptance/README.md)在本机验证授权隔离、断线续读和并发追加。
