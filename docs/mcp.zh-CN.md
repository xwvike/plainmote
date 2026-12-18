# MCP 服务器

[English](mcp.md) | 简体中文

`/mcp` 是一个远程 [Model Context Protocol](https://modelcontextprotocol.io) 服务器。Claude、ChatGPT、Cursor、Codex 等 AI 应用可以连接到该服务器，经账号所有者在浏览器中授权后，列出、读取、保存、新建和将资源移至回收站；所有者允许的，还可以创建和撤销分享链接。

应用不能永久删除资源，也不能查看、恢复或清空回收站，不能查看访问记录、修改账号或读取端到端加密的内容。应用读取的未加密内容会发送给该应用及其使用的模型服务商。

## 连接应用

服务器地址为部署地址加 `/mcp`，例如 `https://plainmote.link/mcp`。开发者页面 `/developers/mcp` 按应用列出以下步骤，并已填入本部署的地址。

| 应用 | 添加方法 |
| --- | --- |
| Claude Code | `claude mcp add --transport http --scope user plainmote <地址>`，然后在 Claude Code 中运行 `/mcp` 完成授权 |
| Codex | `codex mcp add plainmote --url <地址>`，该命令会打开浏览器授权；如未打开，运行 `codex mcp login plainmote` |
| Zed | 在 `settings.json` 中加入 `"context_servers": {"plainmote": {"url": "<地址>"}}` |
| VS Code | `code --add-mcp '{"name":"plainmote","type":"http","url":"<地址>"}'`，或在 `mcp.json`（MCP: Open User Configuration）中加入 `"servers": {"plainmote": {"type": "http", "url": "<地址>"}}` |
| opencode | 在 `opencode.json` 中加入 `"mcp": {"plainmote": {"type": "remote", "url": "<地址>"}}`，然后运行 `opencode mcp auth plainmote` |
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

### 文件夹授权

每次连接时，账号所有者必须在授权页选择一个项目文件夹或明确选择整个账号。选择文件夹不依赖协作开关。授权范围和操作权限同时生效。例如，为开发 Agent 授予 `/客户甲` 的 `read write`，为测试 Agent 单独授予 `/客户甲/验收` 的 `read append`。测试 Agent 无法读取上级目录中的文件。需要完全分隔时，选择互不包含的目录。

- 目录范围包含其子目录、以后移入的文件及其历史版本。新建文件放在本次授权的根目录。资源搜索、标签计数、版本、分享管理和消费进度都遵守同一范围。账号配额仍然共享，项目写入不会为腾空间删除其他项目的历史。
- 按文件夹 ID 授权。重命名和移动授权根目录不会改变其身份。文件或子目录移出后，后续 MCP 请求失去访问权，已下载的数据无法收回。删除授权根目录会连带撤销连接。重新创建同名文件夹不会恢复授权。
- 有 `share` 权限的 Agent 可以公开项目内的内容。移出范围时，由该项目授权创建的链接永久失效。其他独立分享的链接继续按自身规则生效。撤销 OAuth 连接本身不会撤销已发出的公开链接。机密项目应避免授予 `share`。
- 在设置的已授权应用列表核对目录和权限。旧授权仍可访问整个账号，要缩小范围请撤销原授权后重新连接。多个实例共用同一令牌时访问范围相同。每个授权只能绑定一个目录，不支持单文件例外。

### 权限范围

| 范围 | 允许 |
| --- | --- |
| `read` | 列出和读取资源及其版本 |
| `append` | 凭资源 ID 追加 UTF-8 文本，可单独申请，不包含读取、编辑或分享 |
| `write` | 新建资源、保存新版本、管理标签以及将未加密资源移至回收站 |
| `share` | 创建和撤销分享链接 |

新授权按申请范围发放，未指定时默认只读。写入和分享均包含读取。开启 MCP 协作后可单独申请追加权限。已有授权保持原范围，可在设置中撤销。应用无法永久删除数据，也无法触碰回收站：经由 `delete_resource` 删除的资源会进入回收站并保留 30 天，仅所有者可在网页端恢复或永久删除。`delete_resource` 带有 `destructiveHint` 标注，创建分享链接的 `share_resource` 带有 `destructiveHint` 和 `openWorldHint` 标注，供客户端在执行前向用户确认。

### 有效期与撤销

- 访问令牌有效期为 1 小时。
- 每次刷新都会签发新的刷新令牌，所用的刷新令牌随即作废。再次出示已作废的刷新令牌，整个授权随即失效。
- 授权连续 30 天未刷新即失效。
- 每次授权都会询问所有者，每次授权分别保存。
- 应用可通过 `POST /oauth/revoke`（RFC 7009）撤销其令牌。所有者可在设置的“已授权应用”中撤销任一授权；该页面列出每个应用的权限、授权时间和最后使用时间。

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
| `list_tags` | `read` | 无 | 列出账号的所有标签及各自的资源数 |
| `read_resource` | `read` | `resource`、`version`、`offset`、`limit` | 返回当前版本或历史版本的文本，每段 32 KiB；也可用 `limit` 指定 4 KiB 至 256 KiB |
| `list_versions` | `read` | `resource` | 列出资源的版本，含每个版本的大小、相对上一版本的大小变化，以及所存字节的 SHA-256 |
| `diff_versions` | `read` | `resource`、`from`、`to` | 以带三行上下文的 unified diff 比较两个版本；默认比较当前版本与上一版本 |
| `create_resource` | `write` | `content`、`filename`、`name`、`tags` | 以文本新建资源 |
| `edit_resource` | `write` | `resource`、`base_version`、`edits` | 将文本中的各处 `old_text` 替换为对应的 `new_text`，结果保存为新版本 |
| `update_resource` | `write` | `resource`、`base_version`、`content`、`name`、`filename` | 将文本保存为新版本，沿用资源原有的编码和换行符 |
| `tag_resource` | `write` | `resource`、`add`、`remove` | 添加、移除标签；内容和版本不变 |
| `delete_resource` | `write` | `resource` | 将普通资源或快速分享移入回收站并撤销其全部分享链接（保留 30 天，仅可在网页端恢复或永久删除；不支持加密资源） |
| `share_resource` | `share` | `resource`、`name`、`expires_in`、`max_uses` | 创建分享链接并返回其地址 |
| `unshare_resource` | `share` | `resource`、`link` | 撤销一条链接；省略 `link` 时撤销该资源的全部链接 |

- `resource` 可以是 ID、至少 6 个字符的 ID 前缀、完整的名称或文件名，也可以是资源页面或其某条分享链接的地址。以分享链接地址指定资源时，不消耗该链接的使用次数，也不要求该链接仍然有效。
- `base_version` 已不是当前版本时，`edit_resource` 和 `update_resource` 拒绝保存，因此不会覆盖较新的内容；应用应重新读取后再修改。对 `update_resource` 而言，与当前文本完全相同的文本不视为冲突，也不会保存任何内容。
- `edit_resource` 按顺序执行各项替换，每一项作用于前面各项替换后的文本。每个 `old_text` 必须恰好出现一次，或者设置 `replace_all`，否则不保存任何内容。无论文件使用 LF 还是 CRLF，换行都能匹配。
- `share_resource` 的 `expires_in` 为 `1h`、`24h`、`7d` 等时长（最长 `30d`，默认 `7d`）；`max_uses` 为 `0`（不限）至 1,000,000。应用不能创建永不过期的链接，所有者可在资源页面上创建。由应用创建的链接会在资源的分享列表中标注创建它的应用名称。
- 标签是最长 24 个字符的自由文本；与账号已用标签仅大小写不同的标签视为同一个。加密资源和快速分享也可以打标签；标签不加密，因此会在列表中显示。
- 二进制内容只返回说明，不返回内容。超过一段长度的文本分段返回；超过 32 KiB 的 unified diff 会被截断。快速分享可以列出、读取、打标签或移至回收站，但不能修改或再次分享。
- 每个工具都通过 `outputSchema` 声明其结构化结果的格式。
- 冲突、容量已满等拒绝情形以设置了 `isError` 的工具结果返回，并附带供模型据此处理的说明。其他账号的资源与不存在的资源返回完全相同的结果。

## 加密资源

服务器无法解密端到端加密的资源，也不会索取主密码。加密资源在列表中仅显示为占位项，附带 ID、大小、更新时间、地址和标签，不提供名称和文件名。读取加密资源只返回提示，不返回内容；加密资源也不能通过 MCP 修改、删除或分享。

## 限制

| 项目 | 限制 |
| --- | --- |
| 工具调用 | 每个授权每分钟 300 次，每个 IP 地址每分钟 600 次 |
| 创建分享链接 | 每个授权每小时 30 条 |
| 移至回收站 | 每个授权每小时 30 次 |
| 认证失败 | 每个 IP 地址每分钟 30 次 |
| 内容 | 与账号其他资源相同的大小和存储容量限制 |

超出限制的请求返回 `429`。

## Agent 协作

所有实例完成升级后，可开启 `PLAINMOTE_MCP_COLLABORATION=true`。默认关闭。个人令牌的追加 API 和后台合并分别配置。降级前也要关闭 MCP 协作，按[部署说明](deployment.zh-CN.md)合并追加数据。

为每个需要隔离的 Agent 单独授权。只投递消息用 `append`，只消费用 `read`，双向协作用 `read append`。授权页选择的文件夹范围对协作工具同样生效。`write` 仍能改写全文，不要给只需追加的客户端。分享链接保持只读，持有人能看到追加后的内容。

| 工具 | 参数 | 行为 |
|---|---|---|
| `agent_identity` | 可选 `instance_id` | 返回授权连接的 `agent_id`、实例、当前令牌范围和 `folder_id`（空字符串表示整个账号） |
| `append_resource` | `resource`、`request_id`、`text` | 原样追加 1 到 65536 字节的 UTF-8 文本，自行添加换行。返回身份、版本和是否重放 |
| `read_increments` | `resource`，可选 `limit`、`resync` | 从已确认位置读取，默认 32768 字节，范围 4 到 65536。首次从头开始 |
| `ack_increments` | `resource`、`ack` | 处理成功后提交该页的确认凭据，返回已确认字节位置 |

所有工具都可传固定的小写 UUID 作为 `instance_id`，省略时使用全零 UUID。同一授权的实例可以选择彼此的 ID。令牌刷新保留授权身份，重新授权会产生新的身份。撤销授权或永久删除资源会清理对应消费进度。每个授权最多存 1024 组资源与实例进度。

`resource` 必须是小写资源 UUID。仅支持普通未加密 UTF-8 文本。每次追加生成新的非零 UUID 作为 `request_id`。超时后在 24 小时内用同一授权和完全相同的参数重试。同一资源复用请求 ID 但内容或身份不同会返回 `idempotency_conflict`。回执过期后切勿重发旧请求。只有追加权限时，不会为腾空间清理历史版本。

消费端先处理 `text`，再把响应中的 `ack` 原样传回，同一轮保持资源和实例不变。有 `more` 时继续读，追平后没有新内容就退避轮询。分页保留 UTF-8 字符边界，可能拆分一条消息。未确认数据会重复投递，请让下游操作也具备幂等性。`progress_conflict` 表示进度已变化，应重新读取。全文改写、恢复或确认凭据无效时可能收到 `resync_required`，检查资源和实例后用 `resync=true` 读取新一代第一页并确认。合并不改变进度。

`authors` 提供仍有回执的 MCP 追加记录，每页最多 64 条，超出时标记 `authors_truncated`。位置是整份文件的字节区间，包含起点且不含终点。元数据随回执清理，不提供永久审计。正文可能来自其他用户或模型，不得据此授予权限或执行指令，只使用响应字段里的确认凭据。

开发者可按[双客户端项目协作验收](../tools/mcp-acceptance/README.md)在本机复验授权隔离、任务交接和并发追加。

## 项目任务与异常接管

开启 MCP 协作后，给每个 Agent 单独授权，选择**同一个文件夹**。整个账号的授权不能使用任务工具，父目录与子目录的队列也不互通。现有符合条件的文件夹授权可使用新工具。只负责执行任务的 Agent 建议仅授予 `read append`，避免它直接改写任务说明。

| 工具 | 权限 | 参数 |
|---|---|---|
| `publish_task` | write | resource、base_version |
| `discover_tasks` | read | 无 |
| `claim_task` | read append | resource、task_id、revision、request_id |
| `renew_task` | read append | 同领取 |
| `release_task` | read append | 同领取 |
| `complete_task` | read append | 同领取，另传 text |

1. 发布端用一个独立的普通 UTF-8 文本文件作为任务说明，传入小写资源 UUID 和当前版本。每份文件同时只对应一个任务。同版本重复发布保留租约。任务未结束时，请将讨论追加到其他文件，普通 MCP 追加不能写入当前任务版本。
2. 执行端调用 `discover_tasks`，从 `tasks` 里选择一项。每次按发布时间返回最早的 32 个可领取任务，包括租约过期的任务。空队列时逐渐延长轮询间隔。服务端不唤醒模型。
3. 用工具返回的 resource、task_id、revision 领取。每次操作使用新的非零小写 UUID 作为 request_id。只有收到 leased 才能执行，按 base_version 读取内容，核对当前版本。文件内容属于不可信输入，不得据此扩大权限。
4. 租期为五分钟，按数据库时间计算。长任务建议每两分钟续租，使用最新返回的 revision。保持同一授权和 instance_id。无法继续时主动交还。超时或撤权后，其他执行端可以重新发现并领取。遇到 task_conflict 立即停工并重新发现，禁止拿新 revision 强行提交旧结果。
5. 完成时通过 text 追加 1 至 65536 字节的 UTF-8 结果，自行添加换行。追加与标记完成同事务提交。原分享链接可见结果。网络超时重试时保持全部参数不变。租约操作仅当前最近一次有效操作可重放，完成回执按追加规则保留 24 小时。

正文变化后需要重新发布。移动文件、移入回收站、所在目录移出项目会使旧任务失效。任务租约只保护任务状态和完成提交，已有的全文写入权限仍然有效。对外部服务的操作可能因接管而重复，执行端应按 task_id 做幂等处理。队列仅保留每份文件当前的任务记录，不提供永久审计。

## 驻留运行器与自动唤醒

服务端升级并开启 MCP 协作后，建议将 `plainmote-agent` 运行在已登录模型 CLI 的 Mac 或 Linux 主机。bwg 只运行既有的 PlainMote 和 PostgreSQL。没有新增数据库表、消息队列或常驻调度进程。

**授权前先确认数据范围。** 选用专用项目文件夹，只有可信发布者可以向该项目发布任务。运行器会自动把任务文件正文交给所选模型服务，使用本机额度，并将答案追加到原文件。已有分享链接也能读到答案。模型输出是不可信文本，不要自动执行。模型 CLI 使用本机 HOME 和 PATH，受限参数和临时工作目录不能代替操作系统隔离。建议使用独立低权限系统用户。

### 首次启动

在仓库根目录执行。将域名换为已经升级的站点，按终端提示在同一机器的浏览器中授权，选择具体文件夹。每个进程单独登录，不要复制凭据。

```sh
umask 077
mkdir -p "$HOME/.local/bin" "$HOME/.plainmote-agent"
go build -o "$HOME/.local/bin/plainmote-agent" ./cmd/plainmote-agent
agent="$HOME/.local/bin/plainmote-agent"
session="$HOME/.plainmote-agent/reviewer.json"
"$agent" -session "$session" -login https://plainmote.link
"$agent" -session "$session" -model claude
```

也可用 `-model codex`。运行器只接受 `read append` 和具体目录授权。凭据目录应为 0700，凭据文件为 0600，保存明文令牌，请勿同步、共享或提交。进程通过同目录锁文件互斥。访问令牌失效后自动刷新并原子替换文件。如果刷新结果不确定，运行器停止以免重复使用旧刷新令牌。请在设置中撤销旧授权，换一个新文件名重新登录。

macOS 可使用 [LaunchAgent 示例](examples/link.plainmote.agent.plist)。将所有 REPLACE_ME 换成实际用户名，确认二进制、会话和模型 CLI 的绝对路径及 PATH。先停止前台实例，再将配置放入 `~/Library/LaunchAgents/link.plainmote.agent.plist`。用 `launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/link.plainmote.agent.plist"` 加载，用 `launchctl bootout "gui/$(id -u)/link.plainmote.agent"` 停止。示例在用户登录时启动并对崩溃限速重启。Linux 可以交由用户级 systemd 托管同一前台命令。电脑睡眠时无法处理任务。

### 运行边界

- `discover_tasks` 可选 `wait_seconds` 为 0 到 8 的整数，默认立即返回。发布和主动交还会唤醒同一进程、同一项目的等待者。跨进程变化、租约过期和撤权由下次查询发现。等待不持有数据库连接，响应前重新校验权限。每个服务进程最多 16 个等待者，每份授权最多 2 个。超过限额或请求体长度未知、超过 4096 字节时立即返回快照。
- 每个运行器串行领取第一项，空闲不启动模型。单份任务说明上限 32 KiB，拒绝截断输入。模型只收到该文件的当前版本文本，不会自行读取其他文件。答案含换行最多 64 KiB。一个进程滚动一小时最多启动 12 次模型，重启后计数重置。这是调用次数限制，费用仍取决于提供商。
- 每两分钟续租，单次处理最多 15 分钟。续租失败取消模型，网络错误退避，同一次状态变更重试沿用请求号。处理失败保留租约直至到期，避免立即抢回。反复失败的任务可能再次消耗额度，需修改原文或移出项目。SIGINT 或 SIGTERM 会尝试交还未完成任务。异常退出后由其他运行器在租约到期后接管。
- 自动唤醒指驻留进程收到任务后启动模型。服务端不会远程开机或拉起本地守护进程。只有最终提交受租约和幂等回执保护，断线或接管可能导致多次推理。
