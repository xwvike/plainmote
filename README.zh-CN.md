<p align="center">
  <img src="docs/logo.png" alt="PlainMote" width="160" height="160">
</p>

# PlainMote

[English](README.md) | 简体中文

PlainMote 用来托管和传递配置文件、日志、笔记等文件。你可以给每个人或每台机器分发独立链接，分别设置有效期和使用次数，查看访问记录或撤销链接。也可以通过 HTTP API 接入脚本，或通过 MCP 让 AI 应用帮你打理账号内的文件。

参考部署：[plainmote.link](https://plainmote.link)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/quick-share-dark.png">
  <img src="docs/screenshots/quick-share-light.png" alt="快速分享输入框：粘贴的日志中时间、级别和 key=value 均已高亮，下方为 10 分钟至 30 天的有效期刻度">
</picture>

## 功能

- 启用**快速分享**后，无需注册即可在首页粘贴文本、上传文件或用 curl 提交，链接有效期为 10 分钟至 30 天。登录后创建的快速分享会出现在“我的资源”中，到期前可转为普通资源。
- **分享链接**：同一份资源可以发出多条链接，每条有自己的有效期和次数上限，可以单独撤销。链接默认只读。符合条件的 UTF-8 文本可按链接开放[追加或编辑](docs/api.zh-CN.md)，所有持有该地址的人都会获得相应权限。内容更新后链接地址不变。可通过 `ETag` 检查更新。返回 `304` 也计入使用次数。浏览器支持直接预览图片和音视频。
- **版本历史**最多保留每个文件最近的 10 个历史版本，最长 30 天。替换正文后可对比、恢复或另存旧版本。追加文本会推进版本号，不单独保存快照。空间不足时，系统会优先清理最旧的历史版本。
- 移入**回收站**会立即撤销资源的分享链接。资源仍占用额度，30 天内可以恢复，也可以提前永久删除以释放空间。恢复资源不会重新启用旧链接。
- **访问记录**：每次经由链接的访问都记下时间、结果、来源 IP 和客户端，仅所有者可见，默认保留 30 天。
- **标签**：给资源打上 `tmp`、`surge` 这样的文本标签，在列表中按标签筛选。
- **编辑器**：基于 CodeMirror 6，常见配置格式与日志有语法高亮；识别 UTF-8、GB18030、Shift_JIS 等编码，保存时保留原编码和换行符。
- **端到端加密（可选）**：设置主密码后，单个资源或快速分享可以在浏览器中加密后再上传，服务端只保存密文。
- **文件管理**支持 HTTP API 和 MCP。脚本可用[个人令牌](docs/api.zh-CN.md)读写文件。通过 [MCP](docs/mcp.zh-CN.md) 连接的应用可以在授权范围内读写、对比版本和管理分享。按需开启追加和增量读取后，一个应用可以追加日志，另一个从上次确认的位置继续读取。
- **界面**：英语、简体中文、繁体中文、日语、法语和德语，浅色与深色主题。

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/share-links-dark.png">
  <img src="docs/screenshots/share-links-light.png" alt="一份配置及其分享链接：每台机器、每个人各一条，各自的剩余时间与使用次数，已撤销和已用完的链接单独列出">
</picture>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/access-history-dark.png">
  <img src="docs/screenshots/access-history-light.png" alt="访问记录：每次访问的时间、结果、分享链接和来源 IP，机器的轮询与人的打开并列可见">
</picture>

## 用 curl 分享

```bash
tail -n 200 app.log | curl -F 'content=<-' https://plainmote.link/paste
curl --data-binary @app.log 'https://plainmote.link/paste?ttl=1d&filename=app.log'
curl https://plainmote.link/paste    # 输出用法说明
```

`ttl` 可取 `10m`、`1h`、`1d`、`7d` 或 `30d`。响应正文只有一行分享地址，可以直接用于管道或 `$(...)`。

## 安全与隐私

- **链接即凭证**：Token 为 256 位随机值，数据库只保存其摘要和加密后的原值。分享地址不被搜索引擎收录，也不能被其他站点嵌入。
- **不托管网页**：HTML、脚本、SVG 等可能被浏览器执行的类型不会按原类型交付；页面只执行本站提供的脚本文件。
- **令牌与授权**可在“设置 › 已授权应用”中分别撤销。服务端只保存个人访问令牌和 MCP 令牌的摘要。两种接口都不能永久删除资源或管理回收站。撤销授权后，已发出的分享链接仍需单独撤销。
- **端到端加密**：在浏览器中使用 WebCrypto，AES-256-GCM；主密码不离开设备。解密依赖 JavaScript；主密码和恢复密钥都遗失后内容无法恢复；标签、内容大小和访问记录不加密。4 位口令只能防止偶然看到链接的人，敏感内容请用带密钥的完整链接。设计与威胁模型见 [端到端加密](docs/encryption.zh-CN.md)。

## 自部署

PlainMote 是单个无状态的 Go 服务，需要 PostgreSQL、S3 兼容对象存储（如 Cloudflare R2、RustFS），以及用于登录的 GitHub 或 Google OAuth。镜像 `ghcr.io/xwvike/plainmote` 提供 amd64 与 arm64 版本，服务器上只需要 `compose.yaml` 和 `.env`：

```bash
cp .env.example .env    # 填写镜像版本、数据库、对象存储、OAuth 和密钥
docker compose up -d
```

环境变量、外部服务、公网入口、升级与备份见 [部署文档](docs/deployment.zh-CN.md)。

- **管理**：服务不含管理页面，而是提供以 Ed25519 签名保护的管理接口和 `cmd/plainmote-admin` 命令行工具。见 [管理文档](docs/admin.zh-CN.md)。
- **法律文本**：设置 `PLAINMOTE_CONTACT_EMAIL` 后，服务提供关于、隐私政策、服务条款和联系页面。这些文本按参考部署的实际情况编写，**自部署时请按所在地区的法律和自己的运营情况修改**（`internal/web/templates/legal_*.html`）。

## 文档

- [部署](docs/deployment.zh-CN.md)：镜像、外部服务、环境变量、公网入口、升级与备份
- [管理](docs/admin.zh-CN.md)：管理功能、启用方法与管理接口
- [HTTP API](docs/api.zh-CN.md)：设备授权、令牌、`/api/v1/` 接口与分享链接读写
- [MCP 服务器](docs/mcp.zh-CN.md)：连接 AI 应用、授权、工具与限制
- [端到端加密](docs/encryption.zh-CN.md)：密钥、格式、流程与威胁模型

## 开发

```bash
docker compose -f compose.dev.yaml up --build
```

应用地址为 `http://localhost:8964`，RustFS 控制台为 `http://localhost:9001/rustfs/console/`（用户名 `plainmote`，密码 `plainmote-secret`）。登录需要在 `.env` 中配置 GitHub 或 Google 的 OAuth 参数。

运行测试：

```bash
docker compose -f compose.dev.yaml up -d postgres
PLAINMOTE_TEST_DATABASE_URL='postgres://plainmote:plainmote@127.0.0.1:54329/plainmote?sslmode=disable' go test ./...
go vet ./...
node tools/e2ee/e2ee_test.mjs
npm --prefix tools/codemirror test
```

装有 Node.js 时，`go test` 还会运行浏览器端的加密、对比与导出模块测试；没有则跳过这些测试。编辑器的依赖以 bundle 形式随仓库提交，运行时不从 CDN 加载；重建执行 `tools/codemirror/build.sh`，常规构建不需要 Node.js。

```text
cmd/plainmote/       服务入口
cmd/plainmote-admin/ 管理密钥生成与请求签名工具
internal/app/        服务组装与 HTTP 生命周期
internal/auth/       GitHub OAuth 与 Google OpenID Connect
internal/blob/       S3 兼容对象存储
internal/config/     环境变量解析与校验
internal/linediff/   版本页面与 MCP 共用的行级差异比较
internal/store/      PostgreSQL schema 与业务约束
internal/upstream/   从公网地址读取 MCP 客户端元数据文档
internal/web/        路由、页面、静态资源与公开分发
tools/               编辑器 bundle 与加密测试
docs/                部署、管理与接口文档，以及图片
```

## 许可证

Copyright (C) 2026 xwvike

本项目以 [GNU Affero General Public License v3.0](LICENSE) 发布。修改本项目并通过网络向他人提供服务的，须向这些用户提供修改后的源代码。

第三方组件（CodeMirror 等，MIT；jschardet，LGPL-2.1）的许可证见 [`tools/codemirror/NOTICE.md`](tools/codemirror/NOTICE.md)。
