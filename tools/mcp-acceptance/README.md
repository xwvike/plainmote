# 双客户端项目协作验收

Go SDK v1.8.0 扮演开发端，TypeScript SDK v1.32.1 在独立 Node 进程中扮演验收端。两者通过 Streamable HTTP 访问本机随机端口上的 PlainMote HTTP 服务。独立 Go 模块隔离了验收依赖，仓库根目录的 `go test ./...` 不会运行本套件。

驱动程序创建临时所有者会话，代替浏览器提交授权表单。两个应用分别通过 HTTP 注册，使用 PKCE 兑换令牌。SDK 各自持有访问令牌，刷新和撤销由驱动程序执行。验收只处理固定测试数据，不调用模型，不执行文档里的指令。第三方登录、桌面客户端界面、生产反代和 TLS 不在覆盖范围内。

## 本机复验

在仓库根目录执行。需要 Go 1.25 以上、支持竞态检测的编译环境、Node.js 24、npm 和 Docker Compose。仅在可信开发环境使用，开发 Compose 使用固定凭据并发布数据库及对象存储端口。每个测试使用独立的 PostgreSQL schema，RustFS 使用开发桶和独立对象键。

```sh
docker compose -f compose.dev.yaml up -d --wait postgres rustfs
docker compose -f compose.dev.yaml run --rm --no-deps rustfs-init
export NO_PROXY=127.0.0.1,localhost
(
  set -e
  cd tools/mcp-acceptance
  npm ci --ignore-scripts --no-audit --no-fund
  go vet ./...
  PLAINMOTE_TEST_INLINE_TEXT=0 go test -race -count=3 -timeout=120s ./...
  PLAINMOTE_TEST_INLINE_TEXT=1 go test -race -count=3 -timeout=120s ./...
)
export PLAINMOTE_TEST_DATABASE_URL='postgres://plainmote:plainmote@127.0.0.1:54329/plainmote?sslmode=disable'
export PLAINMOTE_TEST_RUSTFS=1
go vet ./... && go test -count=1 ./...
```

如果服务仅为本次验收启动，完成后运行 `docker compose -f compose.dev.yaml stop postgres rustfs`。保留开发数据卷。

## 验收记录

两种存储配置各通过三轮竞态检测。每轮检查下列场景。

- 两个客户端各发现 16 个工具，独立授权的身份不同，目录与权限匹配。
- 开发端发布 v1 报告后更新到 v2。验收端在确认前断线，刷新令牌后重收任务，核对 v1、版本历史和差异，回写结论。重复提交和重复确认均成功，原分享链接及账户导出包含完整讨论。
- 父子目录中的同名文件、标签、UUID、前缀和页面链接遵守授权边界。文件移出后旧确认及追加重试被拒，撤权后写入返回 401。仅追加授权无法读取或冒用作者。
- 每轮 8 对并发写入，按返回版本重建正文。相同请求重试不重复写入，跨身份或换内容重用请求号被拒。分页按 UTF-8 字节核对，在页间执行存储迁移并复核回执与进度。全文覆盖后需要重新同步。

并发场景用于验证正确性。存储迁移在两次请求之间执行，未测在线迁移和吞吐上限。
