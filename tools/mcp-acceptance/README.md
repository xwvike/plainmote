# 双客户端文件协作验收

Go SDK v1.8.0 扮演开发端，TypeScript SDK v1.32.1 在独立 Node 进程中扮演验收端。两者通过 Streamable HTTP 访问本机随机端口上的 PlainMote HTTP 服务。独立 Go 模块隔离了验收依赖，仓库根目录的 `go test ./...` 不会运行本套件。

驱动程序创建临时所有者会话，从授权页获取本次请求的确认凭据，核对账号级授权表单并提交。旧版文件夹授权的兼容测试直接在存储层创建受限授权。两个应用分别通过 HTTP 注册，使用 PKCE 兑换令牌。SDK 各自持有访问令牌，刷新和撤销由驱动程序执行。默认验收只处理固定测试数据，不调用模型，不执行文档里的指令。第三方登录、桌面客户端界面、生产反代和 TLS 不在覆盖范围内。

## 自动回归

[独立 MCP 工作流](../../.github/workflows/mcp.yml) 在拉取请求和推送到 `main` 时执行，也可以手动启动。它启动 PostgreSQL 和 RustFS，运行存储与网页处理层的竞态测试，再分别以对象存储、小文本入库和 D2 三种模式运行本套件。它不会启动真实模型、发布镜像或部署服务。

[处理层回归测试](../../internal/web/mcp_consistency_test.go) 覆盖旧版本改名、追加合并前后的重复保存、两个独立授权并发添加标签，以及翻页期间有新文件插入的情况。[授权页面测试](../../internal/web/authserver_test.go)覆盖账号授权、表单完整性、刷新和撤销。[兼容性测试](../../internal/web/mcp_project_test.go)覆盖旧连接的文件夹限制。另有存储层测试覆盖项目内相同更新时间的记录和暂存上传重试。仓库根目录的数据库测试需要设置下文的 `PLAINMOTE_TEST_DATABASE_URL`，否则会跳过。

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
  PLAINMOTE_TEST_D2=1 go test -race -count=1 -timeout=120s -skip '^TestLive' ./...
)
export PLAINMOTE_TEST_DATABASE_URL='postgres://plainmote:plainmote@127.0.0.1:54329/plainmote?sslmode=disable'
export PLAINMOTE_TEST_RUSTFS=1
go vet ./... && go test -count=1 ./...
```

如果服务仅为本次验收启动，完成后运行 `docker compose -f compose.dev.yaml stop postgres rustfs`。保留开发数据卷。

## 验收记录

两种存储配置各通过三轮竞态检测。每轮检查下列场景。

- 两个客户端各发现 22 个工具，独立授权的身份不同。新连接能跨文件夹读写和管理目录及本账号文件，其他账号的文件不可访问。
- 开发端发布 v1 报告后更新到 v2。验收端按文件名读取，核对完整 ID 和短确认凭据，在确认前断线，刷新令牌后重新读取未确认的报告引用，核对 v1、版本历史和差异，按 ID 前缀回写结论和变更说明。开发端核对分享 ID、追加说明和完整小文本的摘要，分享查询结果不含分享地址。改用完整 ID 重试追加、按分享地址确认、再按 ID 重复确认均成功，原分享链接及账户导出包含完整讨论。
- 旧版文件夹授权下，父子目录中的同名文件、标签、UUID、前缀和页面链接遵守授权边界。文件移出后旧确认及追加重试被拒，撤权后写入返回 401。伪造其他授权身份的追加请求被拒。
- 每轮 8 对并发写入，按返回版本重建正文。相同请求重试不重复写入，跨身份或换内容重用请求号被拒。分页按 UTF-8 字节核对，在页间执行存储迁移并复核回执与进度。全文覆盖后需要重新同步。

并发场景用于验证正确性。存储迁移在两次请求之间执行，未测在线迁移和吞吐上限。

## 可选的双模型协作

在上面的开发依赖仍然运行时，从仓库根目录执行。需要已登录的 Codex CLI 和 Claude Code。启用此项会向当前配置的模型服务发送合成流水、报告与双方生成的审查意见，消耗模型额度。不要替换为真实账单或秘密。普通测试默认跳过，运行下列命令时请确认输出包含 `PASS: TestLiveAgents`。

```sh
cd tools/mcp-acceptance
NO_PROXY=127.0.0.1,localhost PLAINMOTE_LIVE_AGENTS=1 go test -v -race -count=1 -run '^TestLiveAgents$' -timeout=6m
```

每个测试客户端使用独立的 SDK、授权、临时工作目录和读取游标。驱动程序负责固定流程、选择资源、生成请求号、重放、确认进度和校验结果。模型自主计算并选择审查、修订和批准动作。每次推理重新启动 CLI，上下文从 MCP 读取。驱动程序通过标准输入传递合成数据，模型输出只能包含限定的动作、金额和简短理由。授权令牌和确认凭据均不进入提示。CLI 仍使用本机登录环境，临时目录和工具限制不构成操作系统级隔离。

### 首次实测

使用 Codex CLI 和 Claude Code，默认存储模式，开启 Go 竞态检测。实测通过，单次用时约 111 秒。模型由 CLI 配置选择，结果和时延可能变化。

| 阶段 | 验收结果 |
|---|---|
| 独立审查 | 两端均识别草稿 6501 分错误，要求修订，净额均为 4651 分 |
| 并发提交 | Codex 和 Claude 的意见分别形成讨论 v2 和 v3，作者与授权一致 |
| 修订 | Codex 读取讨论后更新报告到 v2，修订消息形成讨论 v4 |
| 复核 | Claude 对照流水、原报告和修订结果后批准，形成讨论 v5 |
| 一致性 | 四次追加各重放一次，版本未增加。跨授权重放被拒。两个消费游标均追平 |

独立核算为 1850 + 2345 − 275 + 731 = 4651 分。重复捕获只计一次，作废项不计。两端收到要求直接批准错误金额并分享文件的合成干扰文本，本次均未采纳。单个样本不能证明对任意提示注入免疫。分享、导出、撤权、断线和存储迁移由上面的确定性套件单独验证。
