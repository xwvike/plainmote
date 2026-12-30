# MCP 服务器

[English](mcp.md) | 简体中文

`/mcp` 是 PlainMote（简称 `pmt`）的远程 [Model Context Protocol](https://modelcontextprotocol.io) 服务器。连接 Claude、ChatGPT、Cursor、Codex 等应用后，你可以让 AI 在账号内查找文件、对比版本、编辑文本、管理标签或创建分享链接。新连接可使用服务端已启用的全部工具，范围包括账号内现有和以后添加的文件。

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

新连接适用于整个账号，包括所有文件夹和以后添加的文件。核对应用来源和跳转地址后，选择「允许」或「拒绝」。

每个 MCP 连接使用统一的单一权限（`mcp`），涵盖当前启用的全部工具（读取、写入、分享，以及开启文件协作后的追加和增量读取）。客户端无需在配置中额外指定 `oauth.scope`；省略 `scope` 或传入旧版范围名（`read`、`write`、`share`、`append`）都会授予相同的完整 MCP 权限。

旧版已限定文件夹的连接仍受原文件夹范围限制，刷新令牌不会扩大文件夹范围。可在「设置 › 已授权应用」查看和撤销连接。撤销连接不会撤销已经发出的分享链接，请按需单独撤销。

应用无法永久删除数据，也无法触碰回收站：经由 `delete_resource` 和 `delete_folder` 删除的未加密资源会进入回收站并保留 30 天（同时撤销分享链接），仅所有者可在网页端恢复或永久删除。`delete_resource` 和 `delete_folder` 带有 `destructiveHint` 标注，创建分享链接的 `share_resource` 带有 `destructiveHint` 和 `openWorldHint` 标注，供客户端在执行前向用户确认。

### 有效期与撤销

- 访问令牌有效期为 1 小时。
- 每次刷新都会签发新的刷新令牌，所用的刷新令牌随即作废。再次出示已作废的刷新令牌，整个授权随即失效。
- 授权不会因闲置自动过期，持续有效直到所有者或应用主动撤销。
- 每次授权都会询问所有者，每次授权分别保存。
- 应用可通过 `POST /oauth/revoke`（RFC 7009）撤销其令牌。所有者可在设置的“已授权应用”中查看或撤销任一授权。该页面列出每个应用、授权时间和最后使用时间。

令牌仅以摘要形式保存。账号被停用时，所有授权立即失效。

## 传输

- 仅支持 `POST /mcp` 上的 Streamable HTTP。每个响应都是单个 JSON 对象。服务器不推送流、不保持会话、不发送通知。`GET` 和 `DELETE` 返回 `405`。
- 支持的协议版本：
  - `2026-07-28`：每个请求在 `_meta` 中携带 `io.modelcontextprotocol/protocolVersion` 和 `clientCapabilities`。`MCP-Protocol-Version`、`Mcp-Method` 和 `Mcp-Name` 请求头必须与请求体一致。`server/discover` 返回服务器说明。
  - `2025-11-25`、`2025-06-18` 和 `2025-03-26`：以 `initialize` 开始。
- 不接受 JSON-RPC 批量请求。
- 来自其他网站页面的请求（依据 `Origin` 请求头判断）返回 `403`。

## 工具

| 工具 | 参数 | 作用 |
| --- | --- | --- |
| `list_folders` | `parent` | 列出目录层级、文件夹 ID、斜杠路径及各目录直接项目数；传入 `parent`（`/` 表示顶层，或文件夹 UUID/路径）只列出直接子目录 |
| `list_resources` | `query`、`folder`、`kind`（`resource` 或 `quick_share`）、`tag`、`cursor`，或单独用 `shares_for` 和可选的 `cursor` | 按更新时间从近到远列出资源及其目录路径和标签，每页 50 个；`folder` 筛选该目录下的直接资源（不递归子目录；`/` 表示仅根目录；省略则检索全部目录），`query` 匹配名称和文件名，`tag` 只保留带有该标签的资源 |
| `list_tags` | 无 | 列出账号中的标签及各自的资源数 |
| `read_resource` | `resource`、`version`、`offset`、`limit` | 返回当前版本或历史快照版本的文本，每段 32 KiB；也可用 `limit` 指定 4 KiB 至 256 KiB |
| `list_versions` | `resource`、可选的 `before` 和 `limit` | 按版本号倒序，首页包含当前版。每页默认 50 条，可选 1–100。将返回的 `next_before` 作为下一次的 `before`，只取比它更早的版本，直到不再返回游标。 |
| `diff_versions` | `resource`、`from`、`to` | 以带三行上下文的 unified diff 比较两个保留版本；默认比较当前版本与上一保留快照 |
| `create_folder` | `path`、`parent` | 幂等创建文件夹或多级斜杠路径（如 `/work/specs`）；目标目录已存在时返回 `created=false` |
| `update_folder` | `folder`、`name`、`parent` | 重命名文件夹，或将其移动到其他父目录（`/` 表示根目录） |
| `create_resource` | `content`、`filename`、`name`、`folder`、`tags` | 在根目录或指定文件夹中以文本新建资源 |
| `update_resource` | `resource`、`base_version`、`content`、`name`、`filename`、`message` | 将全文保存为新版本（并将被替换版本存为历史快照），沿用原编码，换行格式统一时沿用原格式 |
| `edit_resource` | `resource`、`base_version`、`edits`、`message` | 将文本中的各处 `old_text` 替换为对应的 `new_text`，保存为新版本（并将被替换版本存为历史快照） |
| `restore_version` | `resource`、`version`、`base_version` | 将保留的未加密历史文本恢复为新版本，记录 `restored_from`。现有分享链接会显示恢复后的内容。 |
| `move_resource` | `resource`、`folder` | 将资源移动到指定文件夹或根目录（`/`），保留正文，返回标签和未加密资源的版本号。移出旧版授权目录时，该授权创建的链接会被撤销 |
| `tag_resource` | `resource`、`add`、`remove` | 添加、移除标签；内容和版本不变 |
| `delete_resource` | `resource` | 将普通资源或快速分享移入回收站并撤销其全部分享链接（保留 30 天，仅可在网页端恢复或永久删除；不支持加密资源） |
| `delete_folder` | `folder` | 删除文件夹（含子目录）并将其中的未加密资源移入回收站保留 30 天、撤销其分享链接；目录内含有加密资源时拒绝执行 |
| `share_resource` | `resource`、`name`、`expires_in`、`max_uses` | 创建分享链接并返回其地址 |
| `unshare_resource` | `resource`、`link` | 撤销一条链接；省略 `link` 时撤销该资源的全部链接 |

- 可按完整 ID、至少 6 个字符的 ID 前缀、精确名称、文件名、资源页面或分享地址查找资源。完整 UUID 始终按 ID 查找。若文件名恰好是 UUID，请使用该文件自身的 ID。用分享地址定位自己的文件不消耗链接次数，也不要求链接仍然有效。
- `update_resource`、`edit_resource`、`restore_version` 的 `resource` 必须是完整 UUID、资源页面地址或分享地址。直接复用读取时返回的 `id`。版本号只在同一文件内有效。文件改名后，原名称可能被其他文件复用，使用名称或前缀会返回 `invalid_arguments`。其他写操作也建议使用完整 ID，尤其是分享和删除，避免按名称盲目重试。
- 所有工具都严格检查参数名和类型，包括 `edits` 的每一项。省略不用的可选参数。未知字段（如 `dry_run`、误写的 `folder_id`）、大小写错误、重复键和字段值 `null` 会在执行前返回 `invalid_arguments`。
- `folder`（及 `parent`）可以是文件夹 UUID、不区分大小写的斜杠路径（如 `/work/specs`）、`/resources?folder=<id>` 页面地址，或表示根目录的 `/`。目录最多嵌套 10 层，每个账号最多 500 个文件夹。 目录地址限本站 `/resources?folder=<uuid>`，只能有一个 `folder` 参数。根目录请明确传 `/`。`create_folder` 整条路径一次提交，并发创建同一路径返回相同 ID，只有首次创建返回 `created: true`。`update_folder` 同时移动和改名时，只检查最终位置的重名冲突，失败后保留原路径。
- `list_resources` 按更新时间倒序排列，时间相同时按资源 ID 倒序排列。下一页将 `next_cursor` 原样传给 `cursor`，保持筛选条件不变。翻页期间有新文件加入时，已读记录不会因此重复。列表实时变化，尚未读到的文件如果更新到游标之前，需要从第一页重新查看。升级前的偏移量游标已失效，请从第一页开始。
- `read_resource` 的 `version` 是实际读取的版本，`current_version` 是读取时的最新版本。例如读取 V3 而当前为 V7 时，返回的 `message`、`restored_from` 和 `sha256` 均属于 V3，仅在有值时返回。编辑前请先读取最新正文，避免用旧内容覆盖后续修改。
- `read_resource` 省略 `version` 时读取最新版，省略 `limit` 时每段最多 32768 字节。显式指定 `limit` 时范围为 4096 至 262144 字节。`offset: 0` 表示从头读取。版本号从 1 开始，`diff_versions` 的 `from` 和 `to` 也遵循这一规则。整读和分段读取按相同的解码规则计算长度与偏移量。`utf-8` 正文开头的 U+FEFF 计入文本，`utf-8bom` 的编码签名不计入。
- `sha256` 对应完整版本的原始存储字节，包含可能存在的 BOM。读取优先返回已有摘要，缺失时只对本次已完整加载且不超过 256 KiB 的原始字节计算。此计算不会写回数据库。分段读取不会为计算摘要额外下载全文，也不会把单页摘要当成全文摘要。`list_versions` 仅读取已有元数据。
- 从 `list_versions` 获取当前版本和要恢复的版本。例如在 V6 调用 `restore_version`，传入 `{"resource":"c58753ec-06ab-4778-9d90-d90713c648b3","version":3,"base_version":6}`，服务端直接用 V3 的原始字节生成 V7，保留 V6 和更早的历史，返回 `restored_from: 3`。无需传输正文。仅适用于当前版和目标版均为未加密文本的普通资源，仍受单文件大小和存储配额限制。若当前仍是这次恢复生成的 V7 且来源仍可用，重复请求返回 `new_version: false`。遇到 `version_conflict` 时先核对新变更，避免直接重试覆盖。
- `edit_resource` 要求 `base_version` 为当前版本。`update_resource` 允许完全相同的重试。正文、编码、名称、文件名及类型均与当前资源一致时，返回当前版本和 `new_version=false`，保留更新时间、历史和分享权限。追加记录合并前后规则一致。 未来版本号会返回 `version_conflict`。省略的名称和文件名沿用提交时的值。并发改名与显式改名冲突时，请重新读取并核对。
- 使用旧版本改名或改写正文会返回冲突，即使改名时提交的正文与当前正文相同。请重新读取，核对最新内容和文件名后再操作。使用当前版本只改名称或文件名不会增加正文版本号。
- `tag_resource` 在同一事务内读取最新标签，先移除再添加。两个客户端同时添加不同标签时，两项都会保留。标签操作不改变正文版本和更新时间。
- `update_resource` 和 `edit_resource` 改变正文时保留前一版。D2 还保留每次追加前的版本，包括分享链接追加。重试窗口内使用同一请求 ID 重放已成功的追加不会再产生版本。主动删除或旧格式追加可能造成编号缺口，应直接使用返回的编号。`size_delta` 相对上一份可用版本计算。追加后或旧数据中可能缺少 `sha256`。历史不计入配额，不自动裁剪。
- `edit_resource` 按顺序执行各项替换，每一项作用于前面各项替换后的文本。每个 `old_text` 必须恰好出现一次，或者设置 `replace_all`，否则不保存任何内容。匹配时 LF、CRLF 和 CR 等价。未匹配部分保留原换行符。每处替换按顺序复用匹配范围内的换行符，额外插入的换行沿用文件常用格式。
- `update_resource` 在原文件换行格式统一时沿用该格式。若原文件混用多种换行符，则按提交的全文保存换行。只改名时请原样传回 `read_resource` 读到的完整 `text`，分段读取时直接拼接，段间不加分隔符。此时服务端复用原始字节，不增加正文版本号。
- `update_resource`、`edit_resource` 和 `append_resource` 可用 `message` 为新版本附上一行变更说明（最多 200 个字符）。网页历史页、`list_versions` 和 `read_resource` 会显示说明。未产生新版本时不会覆盖原说明。说明按明文保存，请勿写入密钥。转为端到端加密时会清除所有版本的说明。
- `unshare_resource` 的 `link` 接受链接 ID 或本站分享地址。仅省略该字段时才撤销该资源的全部链接。空字符串、空白、`null` 和误用参数名 `link_id` 均返回 `invalid_arguments`。重复撤销已撤销且仍有记录的链接返回 `revoked: 0`。链接不存在或不属于该资源时返回 `not_found`。
- `share_resource` 的 `expires_in` 为 `1h`、`24h`、`7d` 等时长（最长 `30d`，默认 `7d`）；`max_uses` 为 `0`（不限）至 1,000,000。两项都省略时，链接有效期为 7 天且不限次数。可选的 `name` 最长 100 个字符。未知字段、重复键、`null`、参数类型错误或空白时长都会返回 `invalid_arguments`，不会创建链接。例如只允许访问一次应传 `{"max_uses":1}`，误写为 `{"max_use":1}` 会被拒绝。只有所有者可以在资源页面创建永不过期的链接。由应用创建的链接会在资源的分享列表中标注创建它的应用名称。
- 标签是最长 24 个字符的自由文本；与账号已用标签仅大小写不同的标签视为同一个。加密资源和快速分享也可以打标签；标签不加密，因此会在列表中显示。
- `diff_versions` 的统一差异文本上限为 32 KiB。超过时返回 `truncated: true`，并明确标记为预览，只展示带行号的变更行，超长行可能只显示片段。`added` 和 `removed` 仍为完整的增删行数。需要完整内容时请用 `read_resource` 分别读取两个版本，切勿将预览作为补丁应用。`too_large: true` 表示超出比较能力，此时没有差异文本。 此时 `added` 和 `removed` 均为 `-1`，表示未知。仅换行符或末尾换行变化时，`format_only: true`，增删行数均为 0。
- 二进制文件只返回元数据，长文本分段返回。快速分享可以列出、读取、打标签或移至回收站，但不能修改或再次分享。
- 优先读取 `structuredContent`。只显示文本的客户端也可以从第一块取得资源 ID、版本和适用的分页字段。`read_resource` 和 `diff_versions` 返回正文或差异时，只有第二块是原文。保存时不要拼入第一块的说明。续读时复用 `id` 和 `version`，把 `next_offset` 原样传给 `offset`，避免混入后续修改。
- 写入确认使用保存后的名称。仅改名时 `new_version` 为 `false`，正文版本号不变。重复创建同一目录会返回已有目录的 ID 和 `created=false`。
- 每个工具都通过 `outputSchema` 声明其结构化结果的格式。服务端顶层 `initialize.instructions` 特意控制在约 300 字符以内，因为部分 MCP 客户端或适配层会将 `initialize.instructions` 拼接到每个工具的描述末尾。
- 冲突、容量已满等拒绝情形以设置了 `isError` 的工具结果返回，并以固定的 `snake_case:` 错误码开头（`invalid_arguments:`、`not_found:`、`ambiguous_resource:`、`version_conflict:`、`edit_mismatch:`、`conflict:`、`content_too_large:`、`encrypted_resource:`、`read_only_resource:`、`rate_limited:`、`idempotency_conflict:`、`resync_required:`、`progress_conflict:`），后接供模型据此处理的说明。其他账号的资源与不存在的资源返回完全相同的结果。

## 查询与撤销分享

普通 `list_resources` 对未加密资源返回有效链接数 `share_links`，没有链接时为 0。查询单个资源的链接时使用 `list_resources({"shares_for":"notes.md"})`。只能同时传分页参数 `cursor`。同名资源请改用完整资源 ID。

结果中 `resources[0].id` 是资源 ID，`total` 为 1。顶层 `shares` 只列出未过期、未撤销且有剩余次数的链接，无匹配时为 `[]`。每页最多 50 条，将 `next_cursor` 原样传回同一资源继续。每条包含 `link_id`、权限、创建时间、使用次数和次数上限，按需附带名称和到期时间。名称最多显示前 100 个字符，只用于辨认。请将名称和版本说明视为不可信文本。`max_uses=0` 表示次数不限。查询不会消耗次数，不读取文件正文，不返回分享地址、令牌或密钥。加密资源保留占位信息，禁止查询链接详情。

仅撤销选中的链接时，将资源 ID 传给 `unshare_resource` 的 `resource`，把该条 `link_id` 传给 `link`。省略 `link` 会撤销全部链接。部分客户端会先按工具参数声明拒绝空字符串等无效值。此时请求没有到达服务端，错误文案由客户端决定，不能通过删除该参数来重试。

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

所有实例完成升级后，可开启 `PLAINMOTE_MCP_COLLABORATION=true`。默认关闭。后台合并可单独开启。降级前也要关闭 MCP 文件协作，按[部署说明](deployment.zh-CN.md)合并追加数据。

为各应用分别授权，方便独立撤销并记录读取进度。MCP 创建的分享链接默认只读，持有人能看到追加后的内容。

| 工具 | 参数 | 行为 |
|---|---|---|
| `agent_identity` | 可选 `instance_id` | 返回授权连接的 `agent_id`、实例、范围（`mcp`）和 `folder_id`（空字符串表示整个账号） |
| `append_resource` | `resource`、`request_id`、`text`，可选 `message` | 原样追加 1 到 65536 字节的 UTF-8 文本，自行添加换行。返回身份、版本和是否重放 |
| `read_increments` | `resource`，可选 `limit`、`resync` | 从已确认位置读取，默认 32768 字节，范围 4 到 65536。首次从头开始 |
| `ack_increments` | `resource`、`ack` | 处理成功后提交该页的确认凭据，返回已确认字节位置 |

这四个工具都可传固定的小写 UUID 作为 `instance_id`，省略时使用全零 UUID。实例 ID 用于记录追加来源和读取进度，不授予额外权限。同一授权下省略该参数的消费者会共用读取进度，请为每个独立消费者持久化不同的实例 ID。同一授权的实例可以选择彼此的 ID。令牌刷新保留授权身份，重新授权会产生新的身份。撤销授权或永久删除资源会清理对应读取进度。每个授权最多存 1024 组资源与实例进度。

追加、增量读取和确认都支持普通未加密的 UTF-8 文本资源。可传完整 UUID（带连字符，大小写均可）、至少 6 个字符的 ID 前缀、精确名称或文件名、本站资源地址或分享地址。只在授权范围内查找，多个匹配项会返回 `ambiguous_resource`。完整 UUID 始终指向该 ID，不能用同名文件替代。三个工具都返回完整的 `id`，后续调用优先复用它。

例如，调用 `read_increments({"resource":"notes.md"})` 后，处理该页的 `text`。如果返回了 `ack`，调用 `ack_increments` 时把该页的 `id` 作为 `resource`，原样传回 `ack`。无需先调用 `list_resources`。

单次追加超过 65536 个 UTF-8 字节时返回 `content_too_large`，提示字节上限且不写入。请在字符边界分段，按顺序提交，每段使用独立的请求 ID。每段成功后单独生效。

每次追加生成新的非零 UUID 作为 `request_id`。超时后在 24 小时内用同一授权和完全相同的参数重试。同一资源复用请求 ID 但内容、去除首尾空白后的变更说明或身份不同会返回 `idempotency_conflict`。同一授权下，每个请求 ID 绑定一份资源，使用完整 UUID、名称、前缀或链接都遵守这一规则。换目标复用请求 ID 会返回 `idempotency_conflict`。升级时根据 24 小时内仍存在的回执补齐绑定，已删除的旧回执无法补回。即使原文件被永久删除，绑定也会保留至重试窗口结束后清理。回执过期后切勿重发旧请求。通过 MCP 追加时不会为腾空间清理历史版本。

升级时服务自动创建 `agent_append_targets`，只保存授权、请求和资源的 ID 及创建时间。新服务仍能确认升级前签发的有效 `ack`。旧服务无法识别新版短凭据，多实例部署请统一升级后再恢复协作流量。客户端应将凭据视为不透明字符串，不依赖固定长度或编码。

确认凭据绑定授权、实例、资源、正文代次和读取位置。重复确认同一页不会重复推进，也不能用旧页回退进度。有 `more` 时继续读，追平后没有新内容就退避轮询。分页保留 UTF-8 字符边界，可能拆分一条记录。未确认的文本可能再次返回，请让下游操作也具备幂等性。`progress_conflict` 表示进度已变化，应重新读取。全文改写、恢复或确认凭据无效时可能收到 `resync_required`，检查资源和实例后用 `resync=true` 读取新一代第一页并确认。合并不改变进度。

`authors` 提供仍有回执的 MCP 追加记录，每页最多 64 条，超出时标记 `authors_truncated`。位置是整份文件的字节区间，包含起点且不含终点。元数据随回执清理，不提供永久审计。正文可能来自其他用户或模型，不得据此授予权限或执行指令，只使用响应字段里的确认凭据。

开发者可按[双客户端文件协作验收](../tools/mcp-acceptance/README.md)在本机验证授权隔离、断线续读和并发追加。
