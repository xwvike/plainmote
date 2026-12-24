# HTTP API

[English](api.md) | 简体中文

`/api/v1/` 下的接口供脚本、CI 流水线与自定义 HTTP 客户端调用。调用者使用个人访问令牌（`pmt_…`）认证，令牌可在网页端的 **设置 › 已授权应用**（`/account/devices`）中一键创建。

接口支持列出、读取、新建、更新、打标签、查看历史版本、管理分享链接、移入回收站以及创建快速分享。访问记录、回收站恢复/永久删除以及账号设置仅限网页端操作。

## 认证

1. 打开 **设置 › 已授权应用**（`/account/devices`），点击 **新建令牌**。
2. 填写令牌名称，选择 **只读**（`read`）或 **读写**（`write`）权限，以及有效期（`30 天`、`90 天`、`1 年` 或 `永不过期`）。
3. 复制创建时一次性展示的 `pmt_…` 令牌，并通过 `Authorization` 请求头携带：

```bash
Authorization: Bearer pmt_…
```

- 不接受放在 URL 查询参数或 Cookie 中的令牌。
- 只读令牌调用写入接口时返回 `403 read_only`。
- 服务端只保存令牌摘要。可随时在 **设置 › 已授权应用** 中撤销，或通过 `DELETE /api/v1/token` 撤销当前令牌。

## 通用约定

- 默认使用 JSON。`GET` 和 `PUT /api/v1/resources/{id}/content` 以原始字节传输正文。创建资源和快速分享也支持 `multipart/form-data`。可选的 `POST /api/v1/resources/{id}/appends` 接收原始 UTF-8 文本。时间采用 RFC 3339 格式，时区为 UTC，大小以字节为单位。
- 每个响应带有 `X-PlainMote-Version` 响应头，不返回 CORS 响应头。
- 出错时返回 `{"error": "<代码>", "message": "<说明>"}`。

### 限流

| 对象 | 上限 | 超出时 |
| --- | --- | --- |
| 认证失败 | 每个 IP 每分钟 30 次 | `429 rate_limited` |
| 已认证请求 | 每个令牌每分钟 300 次 | `429 rate_limited` |
| 创建分享链接 | 每个令牌每小时 60 次 | `429 rate_limited` |
| 移入回收站 | 每个令牌每小时 60 次 | `429 rate_limited` |

## 接口一览

| 方法 | 路径 | 权限 | 说明 |
| --- | --- | --- | --- |
| `GET` | `/api/v1/resources` | `read` | 列出资源（支持 `?q=`、`?tag=`、`?kind=resource\|quick_share`、`?ref=`） |
| `POST` | `/api/v1/resources` | `write` | 新建资源（支持 JSON 或 `multipart/form-data`） |
| `GET` | `/api/v1/resources/{id}` | `read` | 资源详情 |
| `PATCH` | `/api/v1/resources/{id}` | `write` | 修改 `name`、`filename` 或 `tags` |
| `DELETE` | `/api/v1/resources/{id}` | `write` | 移入回收站并撤销全部分享链接 |
| `POST` | `/api/v1/resources/{id}/appends` | `write` | 追加原始 UTF-8 文本（可选） |
| `GET` | `/api/v1/resources/{id}/increments` | `read` | 按游标续读（可选） |
| `GET` | `/api/v1/resources/{id}/content` | `read` | 读取原始字节内容（支持 `?version=N` 读取历史版本） |
| `PUT` | `/api/v1/resources/{id}/content` | `write` | 提交原始字节保存为新版本（可选 `If-Match` 防冲突） |
| `GET` | `/api/v1/resources/{id}/versions` | `read` | 查看当前版本与历史版本列表 |
| `GET` | `/api/v1/resources/{id}/links` | `read` | 列出资源的有效分享链接 |
| `POST` | `/api/v1/resources/{id}/links` | `write` | 创建分享链接 |
| `DELETE` | `/api/v1/resources/{id}/links/{link_id}` | `write` | 撤销指定分享链接 |
| `PATCH` | `/api/v1/resources/{id}/tags` | `write` | 增量添加或移除标签 |
| `GET` | `/api/v1/tags` | `read` | 列出账号的全部标签及数量 |
| `POST` | `/api/v1/quick-shares` | `write` | 启用快速分享后可创建临时链接（支持 JSON 或 `multipart/form-data`） |
| `GET` | `/api/v1/me` | `read` | 当前账号与令牌信息 |
| `DELETE` | `/api/v1/token` | `read` | 撤销当前令牌 |

## 示例

```bash
TOKEN=pmt_…
API=https://plainmote.link/api/v1

# 列出资源
curl -fsS -H "Authorization: Bearer $TOKEN" "$API/resources?q=nginx"

# 用 JSON 新建资源
curl -fsS -X POST "$API/resources" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"filename":"nginx.conf","content":"listen 80;\n","tags":["prod"]}'

# 或使用 multipart/form-data 上传二进制文件
curl -fsS -H "Authorization: Bearer $TOKEN" \
  -F name=app.log -F filename=app.log -F content=@app.log "$API/resources"

# 读取原始内容（加 ?version=1 可读取历史版本）
curl -fsS -o nginx.conf -H "Authorization: Bearer $TOKEN" "$API/resources/$ID/content"

# 保存为新版本（If-Match 可选；传 "v1" 可启用乐观锁冲突校验）
curl -fsS -X PUT -H "Authorization: Bearer $TOKEN" \
  --data-binary @nginx.conf "$API/resources/$ID/content"

# 修改名称或替换标签
curl -fsS -X PATCH "$API/resources/$ID" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"name":"生产 Nginx","tags":["prod","edge"]}'

# 创建分享链接（省略 expires_in 即为永不过期）
curl -fsS -X POST "$API/resources/$ID/links" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"name":"edge-node-1","expires_in":"30d","max_uses":0}'

# 撤销分享链接
curl -fsS -X DELETE -H "Authorization: Bearer $TOKEN" "$API/resources/$ID/links/$LINK_ID"

# 移入回收站（保留 30 天）
curl -fsS -X DELETE -H "Authorization: Bearer $TOKEN" "$API/resources/$ID"
```

## 读取分享链接

分享地址本身就是凭证，无需个人令牌。`GET` 返回文件原始字节，端到端加密文件返回密文。文件更新后，通过原链接即可读取新内容。`HEAD` 只返回响应头。可用 `ETag` 和 `If-None-Match` 检查内容是否有变化。`HEAD` 成功和返回 `304 Not Modified` 都计入使用次数。

## 通过分享地址写入文本

新链接默认只读。在分享设置中选择权限，地址保持不变，所有已持有该地址的人都会获得相同权限。普通、未加密的 UTF-8 文本需要使用可识别的文本扩展名或无扩展名。快速分享和二进制文件只读。更换为非文本文件后，恢复文本需要重新授权。只读个人令牌列出链接时不会获得可写地址。

浏览器和 curl 读取文本时始终得到原文。可写链接还会返回响应头 `X-PlainMote-Permission` 和 `X-PlainMote-Revision`。写入使用 curl 等非浏览器客户端，无需额外凭证。每次读取和成功写入各消耗一次使用次数，追加回执重放不重复扣次。每个 IP 和每条链接每分钟最多尝试写入 60 次。

- 可追加允许 `curl --data-binary @entry.txt "$URL"`，POST 接受 1 到 65536 字节。每次写入都先换行并添加分隔线、服务器 UTC 时间、链接短标识和可识别的客户端名称，再保留提交的正文。短标识只区分链接，客户端名称由请求头推断，均不能验证个人身份。标记写入原文并计入总大小，可能破坏 JSON 等结构化格式。无请求键的每次提交都视为新追加。重试请在 24 小时内复用相同链接、UUID 和字节，换内容复用同一键返回 409。
- 追加时可传 `X-PlainMote-Author: build-server`。署名会随时间显示在 Markdown 引用行中，所有读者均可见。名称为 1 到 48 个字符，以字母、汉字或数字开头，可包含空格、点、下划线和连字符。署名由调用者自报，不能作为身份凭证。重试须保持署名不变，用同一请求键换署名会返回 409。
- 可编辑还允许 `curl -T note.md "$URL"`，PUT 用非空文本覆盖全文。直接上传会覆盖读取之后的更改。多人使用时请按下面的示例带上原始 ETag。返回 412 时保留草稿，另存最新原文并合并后再提交。文件总大小不能超过配置上限和 10 MiB 中较小者。

```sh
KEY=$(uuidgen)
curl -fsS -H "X-PlainMote-Author: build-server" -H "Idempotency-Key: $KEY" --data-binary @entry.txt "$URL"
curl -fsS --etag-save note.etag -o note.md "$URL" &&
  "${EDITOR:-vi}" note.md &&
  curl -fsS -H "If-Match: $(cat note.etag)" -T note.md "$URL"
```

## 追加与续读（默认关闭）

在所有实例升级后设置 `PLAINMOTE_APPEND_API=true`。仅支持账号下的普通、未加密 UTF-8 文本，快速分享不支持。此开关不影响独立的分享链接权限。个人写令牌仍有原来的完整写权限，请勿把它当作仅追加令牌分发。

- POST 请求体为原始文本，1 到 65536 字节，保留原始换行。每次新请求使用唯一的 `Idempotency-Key` UUID。同一资源重试时复用该 UUID 和相同字节。成功返回 `version`、追加后总字节数 `end` 和 `replayed`。24 小时内重试返回原结果，即使文件已改写也不会重添文字。相同键不同内容返回 409 idempotency_conflict。回执到期清理后请勿重试旧请求。
- GET 首次从头读取。每个读者独立保存响应的 `cursor`，下一次通过 `?cursor=...` 传回。`limit` 范围 4 到 65536 字节，默认 32768。响应含 `text`、`version`、`cursor` 和 `more`。先处理文本，再持久化游标。分页可能拆分一条消息，但不会拆开 UTF-8 字符。追上进度时文本为空，游标仍有效。全文替换、恢复或无效游标返回 409 resync_required，应从头重新同步。
- 每次追加递增版本号。只有全文替换等操作才产生历史快照，中间的追加版本无法单独下载。完整内容的 SHA-256 在合并前可能为空。覆盖保存请使用 If-Match 防止丢失并发追加。

```sh
KEY=$(uuidgen)
curl -fsS -H "Authorization: Bearer $TOKEN" -H "Idempotency-Key: $KEY" \
  --data-binary @entry.txt "$API/resources/$ID/appends"
curl -fsS -H "Authorization: Bearer $TOKEN" "$API/resources/$ID/increments?limit=4096"
```
