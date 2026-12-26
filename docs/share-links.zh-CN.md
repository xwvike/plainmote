# 使用 curl 和分享链接

[English](share-links.md) · [MCP 应用](mcp.zh-CN.md)

在网页端为普通文件创建分享链接时，默认只读、有效期 30 天、不限使用次数。可以在分享设置中调整有效期、使用次数和权限。为不同的收件人或脚本分别创建链接，便于单独撤销。将分享地址保存到本机的 `URL` 环境变量，避免写入公开日志或代码库。

## 读取分享链接

分享地址本身就是凭证。`GET` 返回文件原始字节，端到端加密文件返回密文。文件更新后，通过原链接即可读取新内容。`HEAD` 只返回响应头。可用 `ETag` 和 `If-None-Match` 检查内容是否有变化。`HEAD` 成功和返回 `304 Not Modified` 都计入使用次数。

```sh
curl -fsS -o file.txt "$URL"
```

## 通过分享地址写入文本

新链接默认只读。在分享设置中选择权限，地址保持不变，所有已持有该地址的人都会获得相同权限。普通、未加密的 UTF-8 文本需要使用可识别的文本扩展名或无扩展名。快速分享和二进制文件只读。更换为非文本文件后，恢复文本需要重新授权。

浏览器和 curl 读取文本时始终得到原文。可写链接还会返回响应头 `X-PlainMote-Permission` 和 `X-PlainMote-Revision`。写入使用 curl 等非浏览器客户端，无需额外凭证。每次读取和成功写入各消耗一次使用次数，追加回执重放不重复扣次。每个 IP 和每条链接每分钟最多尝试写入 60 次。

- 可追加允许 `curl --data-binary @entry.txt "$URL"`，POST 接受 1 到 65536 字节。每次写入都先换行并添加分隔线、服务器 UTC 时间、链接短标识和可识别的客户端名称，再保留提交的正文。短标识只区分链接，客户端名称由请求头推断，均不能验证个人身份。标记写入原文并计入总大小，可能破坏 JSON 等结构化格式。无请求键的每次提交都视为新追加。重试请在 24 小时内复用相同链接、UUID 和字节，换内容复用同一键返回 409。
- 追加时可传 `X-PlainMote-Author: build-server`。署名会随时间显示在 Markdown 引用行中，所有读者均可见。名称为 1 到 48 个字符，以字母、汉字或数字开头，可包含空格、点、下划线和连字符。署名由调用者自报，不能作为身份凭证。重试须保持署名不变，用同一请求键换署名会返回 409。
- 可编辑还允许 `curl -T note.md "$URL"`，PUT 用非空文本覆盖全文。直接上传会覆盖读取之后的更改。多人使用时请按下面的示例带上原始 ETag。返回 412 时保留草稿，另存最新原文并合并后再提交。文件总大小不能超过配置上限和 10 MiB 中较小者。

```sh
KEY=$(uuidgen)
curl -fsS -H "X-PlainMote-Author: build-server" -H "Idempotency-Key: $KEY" --data-binary @entry.txt "$URL"
curl -fsS --etag-save note.etag -o note.md "$URL" &&
  "${EDITOR:-vi}" note.md &&
  etag=$(cat note.etag) && test -n "$etag" &&
  curl -fsS -H "If-Match: $etag" -T note.md "$URL"
```

## 快速分享

启用匿名快速分享后，可在终端运行以下命令。将 `BASE` 设为站点地址。上传成功后，服务返回一条临时只读链接。

```sh
curl -fsS -F content=@app.log "$BASE/paste"
```
