<p align="center">
  <img src="docs/logo.png" alt="PlainMote" width="160" height="160">
</p>

# PlainMote

[English](README.md) | 简体中文

PlainMote 是一个可自托管的文件管理与分享服务。在浏览器里整理文件、编辑配置、对比版本，给每个人或每台设备分发独立链接。也可以通过 MCP 让 AI 应用帮你管理文件。

[在线体验](https://plainmote.link/zh-cn/) · [自部署](docs/deployment.zh-CN.md) · [连接 AI 应用](docs/mcp.zh-CN.md)

[![观看 18 秒演示](docs/media/plainmote-promo-zh-cn-poster.png)](docs/media/plainmote-promo-zh-cn.mp4)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/files-zh-cn-dark.png">
  <img src="docs/screenshots/files-zh-cn-light.png" alt="我的资源以图标展示文件夹、配置、日志和笔记，左侧可按标签筛选">
</picture>

## 整理和编辑文件

在「我的资源」中按名称或文件名搜索，用标签筛选，在图标和列表视图之间切换。拖动文件即可移入文件夹，右键可以打开分享设置、查看历史版本或移动文件。

内置编辑器支持常见配置格式和日志的语法高亮，识别 UTF-8、GB18030、Shift_JIS 等编码，保存时保留原编码和换行符。图片、音频和视频可以直接预览。

界面支持简体中文、繁体中文、英语、日语、法语和德语，提供浅色和深色主题。

## 一份文件，多条链接

例如，给两台服务器和测试团队各发一条 `staging.yaml` 链接。修改配置后，三方都能从原地址获取新内容。测试结束时，只需撤销团队的链接，两台服务器仍可继续使用。

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/share-links-zh-cn-dark.png">
  <img src="docs/screenshots/share-links-zh-cn-light.png" alt="测试团队的分享设置，权限为只读，有效期 30 天，使用次数不限">
</picture>

- 网页端为普通文件新建的链接默认只读，30 天有效，不限次数。符合条件的未加密 UTF-8 文本还可开放[追加或编辑](docs/share-links.zh-CN.md)。修改权限立即生效，所有持有该链接的人都会获得新权限。
- 文件所有者可以查看访问时间、结果、来源 IP 和客户端，记录默认保留 30 天。脚本可用 `ETag` 检查更新，成功的 `HEAD` 请求和 `304` 响应也计入使用次数。

## 对比和恢复版本

修改配置后，可以逐行检查改动，恢复旧版本，或将旧版本另存为新文件。

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/versions-zh-cn-dark.png">
  <img src="docs/screenshots/versions-zh-cn-light.png" alt="staging.yaml 从 v1 到 v2 的逐行对比，显示副本数、超时、重试策略和日志级别的变化">
</picture>

历史版本不自动清理，只有当前版本计入存储配额。启用 [D2](docs/d2.zh-CN.md) 后，每次文本追加前的版本都可单独读取、比较或恢复。旧文件的版本号可能不连续。

文件移入回收站后仍占用空间，原分享链接立即撤销。你可以在 30 天内恢复文件，或提前永久删除以释放空间。恢复文件不会重新启用旧链接。

## 通过 MCP 连接 AI 应用

在「开发者 › MCP 服务器」选择应用，按页面提示连接并在浏览器中授权。连接后，可以试试这样的请求。

> 对比 staging.yaml 最近两个版本，解释重试策略的变化。把结论写成 Markdown 笔记，放进 Notes 文件夹。

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/mcp-zh-cn-dark.png">
  <img src="docs/screenshots/mcp-zh-cn-light.png" alt="MCP 服务器设置页，可展开查看 Codex、OpenCode、Claude、ChatGPT 等应用的连接步骤">
</picture>

应用可以创建和移动文件夹、编辑文本、管理标签，以及创建或撤销分享链接。通过 MCP 创建的链接默认有效 7 天，最长 30 天。自部署时还可开启追加和增量读取，让应用从上次确认的位置继续读取日志。

**只授权可信应用。** 新连接可使用全部已启用的工具，范围覆盖整个账号及以后添加的文件。应用读取的明文会发给应用及其模型提供商。应用可以将文件移入回收站，但不能管理回收站、永久删除文件或读取端到端加密文件的明文。

授权不会因闲置自动过期。可在「设置 › 已授权应用」撤销连接，已发出的链接需要单独撤销。详见 [MCP 接入与权限](docs/mcp.zh-CN.md)。

## 快速分享（可选）

临时发送日志时，可以在首页粘贴文本或上传文件，无需登录。链接只读，有效期从 10 分钟到 30 天。登录后创建的快速分享可在到期前转为普通文件。

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/quick-share-zh-cn-dark.png">
  <img src="docs/screenshots/quick-share-zh-cn-light.png" alt="在快速分享编辑器中粘贴 gateway.log，日志级别和参数以不同颜色显示，有效期为 1 小时">
</picture>

自部署默认关闭快速分享。设置 `PLAINMOTE_ANONYMOUS=true` 后，首页和 `/paste` 都可匿名使用。也可以用 curl 提交，成功时返回一行分享地址。

```bash
tail -n 200 app.log | curl -fsS -F 'content=<-' https://plainmote.link/paste
curl -fsS --data-binary @app.log 'https://plainmote.link/paste?ttl=1d&filename=app.log'
```

`ttl` 可选 `10m`、`1h`、`1d`、`7d` 或 `30d`。更多示例见 [分享链接与 curl](docs/share-links.zh-CN.md)。

## 安全与隐私

- **分享地址就是凭证，请妥善保管。** 服务端为分享令牌保存摘要和加密副本，MCP 令牌只保存摘要。
- HTML、脚本和 SVG 等文件不会按可执行的网页内容提供。
- 设置主密码后，可以为文件或快速分享启用**端到端加密**。服务端只保存内容密文，标签、大小和访问记录仍可见。主密码和恢复密钥都遗失后无法恢复内容。分享敏感内容时请使用带密钥的完整链接，避免仅依赖 4 位口令。详见[加密设计与威胁模型](docs/encryption.zh-CN.md)。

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
- [分享链接与 curl](docs/share-links.zh-CN.md) 介绍读取、追加、编辑和快速分享。
- [MCP 服务器](docs/mcp.zh-CN.md)：连接 AI 应用、授权、工具与限制
- [端到端加密](docs/encryption.zh-CN.md)：密钥、格式、流程与威胁模型

## 开发

```bash
docker compose -f compose.dev.yaml up --build
```

应用地址为 `http://localhost:8964`，RustFS 控制台为 `http://localhost:9001/rustfs/console/`（用户名 `plainmote`，密码 `plainmote-secret`）。开发环境默认开启本机登录，无需配置 OAuth。仅在使用 HTTP 回环地址时启用 `PLAINMOTE_DEV_LOGIN`。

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
docs/                部署、管理、分享链接和 MCP 文档，以及截图和演示视频
```

## 许可证

Copyright (C) 2026 xwvike

本项目以 [GNU Affero General Public License v3.0](LICENSE) 发布。修改本项目并通过网络向他人提供服务的，须向这些用户提供修改后的源代码。

第三方组件（CodeMirror 等，MIT；jschardet，LGPL-2.1）的许可证见 [`tools/codemirror/NOTICE.md`](tools/codemirror/NOTICE.md)。
