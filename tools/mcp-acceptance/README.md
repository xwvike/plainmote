# 双客户端项目协作验收

Go SDK v1.8.0 扮演开发端，TypeScript SDK v1.32.1 在独立 Node 进程中扮演验收端。两者通过 Streamable HTTP 访问本机随机端口上的 PlainMote HTTP 服务。独立 Go 模块隔离了验收依赖，仓库根目录的 `go test ./...` 不会运行本套件。

驱动程序创建临时所有者会话，代替浏览器提交授权表单。两个应用分别通过 HTTP 注册，使用 PKCE 兑换令牌。SDK 各自持有访问令牌，刷新和撤销由驱动程序执行。默认验收只处理固定测试数据，不调用模型，不执行文档里的指令。第三方登录、桌面客户端界面、生产反代和 TLS 不在覆盖范围内。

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

- 两个客户端各发现 22 个工具（含六个项目任务工具），独立授权的身份不同，目录与权限匹配。
- 开发端发布 v1 报告后更新到 v2。验收端在确认前断线，刷新令牌后重收任务，核对 v1、版本历史和差异，回写结论。重复提交和重复确认均成功，原分享链接及账户导出包含完整讨论。
- 父子目录中的同名文件、标签、UUID、前缀和页面链接遵守授权边界。文件移出后旧确认及追加重试被拒，撤权后写入返回 401。仅追加授权无法读取或冒用作者。
- 每轮 8 对并发写入，按返回版本重建正文。相同请求重试不重复写入，跨身份或换内容重用请求号被拒。分页按 UTF-8 字节核对，在页间执行存储迁移并复核回执与进度。全文覆盖后需要重新同步。

并发场景用于验证正确性。存储迁移在两次请求之间执行，未测在线迁移和吞吐上限。

## 可选的双模型协作

在上面的开发依赖仍然运行时，从仓库根目录执行。需要已登录的 Codex CLI 和 Claude Code。启用此项会向当前配置的模型服务发送合成流水、报告与双方生成的审查意见，消耗模型额度。不要替换为真实账单或秘密。普通测试默认跳过，运行下列命令时请确认输出包含 `PASS: TestLiveAgents`。

```sh
cd tools/mcp-acceptance
NO_PROXY=127.0.0.1,localhost PLAINMOTE_LIVE_AGENTS=1 go test -v -race -count=1 -run '^TestLiveAgents$' -timeout=6m
```

每个 Agent 使用自己的 SDK、授权、临时工作目录和消费游标。驱动程序负责固定流程、选择资源、生成请求号、重放、确认进度和校验结果。模型自主计算并选择审查、修订和批准动作。每次推理重新启动 CLI，上下文从 MCP 读取。驱动程序通过标准输入传递合成数据，模型输出只能包含限定的动作、金额和简短理由。授权令牌和确认凭据均不进入提示。两个 Agent 都没有分享权限，审查端另无全文写入权限。CLI 仍使用本机登录环境，临时目录和工具限制不构成操作系统级隔离。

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

## 项目任务接管验收

在本目录、同一开发环境中运行。默认套件的 `TestProjectTasks` 覆盖授权、领取重试、续租、交还、接管、共享链接和增量消费。下列可选命令还会使用模型额度。

```sh
NO_PROXY=127.0.0.1,localhost PLAINMOTE_LIVE_AGENTS=1 go test -race -v -run '^TestLiveTaskTakeover$' -count=1 -timeout=4m
```

首次实测耗时约 18 秒。Codex 领取 revision 2 后，驱动程序在测试 schema 内将租约提前置为过期，模拟工作进程失联。Claude 的 SDK 从队列独立发现并领取 revision 3。两模型分别核算出 3193 分，旧提交被拒，新提交重放无重复。模型负责计算及决定完成或交还，轮询、选择首项、领取、故障注入和提交由本地驱动执行。

## 驻留与自动唤醒

默认套件通过真实 OAuth 回调授权，运行两个竞争的客户端，覆盖连续唤醒、空闲不调用、单次提交与中断交还。以下命令从本目录执行。第一条只测本机空闲进程，第二条会启动两个真实模型 CLI 并消耗额度。

```sh
PLAINMOTE_MEASURE_IDLE=1 go test -race -count=1 -run '^TestRunnerIdle$' -v -timeout=60s
PLAINMOTE_LIVE_AGENTS=1 go test -race -count=1 -run '^TestLiveRunner$' -v -timeout=6m
```

首次 macOS 空闲采样 18 秒，RSS 为 12528、12592、12608 KiB，发起 3 次发现请求，没有模型启动。该数字不含服务端和模型进程。独立运行二进制的 Codex 与 Claude 测试均自动领取并算出 2631，原文件仅增加一个版本，SIGTERM 正常退出。

## 双驻留进程异常退出与自然接管

在 macOS 或 Linux 的本目录执行。使用前述本地开发依赖和已登录的 Codex、Claude Code。单独设置以下开关会消耗两端模型额度，测试需等待完整的五分钟租约。常规套件和 `PLAINMOTE_LIVE_AGENTS=1` 都不会触发此测试。

```sh
NO_PROXY=127.0.0.1,localhost PLAINMOTE_LIVE_FAILOVER=1 go test -race -count=1 -v -run '^TestLiveResidentFailover$' -timeout=10m
```

测试同时启动两个独立的 `plainmote-agent` 进程，各自取得同一测试文件夹的 `read append` 授权。两端都无法读取目录外的对照文件。发布者创建带标签和分享链接的合成账单，只发布一次。两个进程自行发现和竞争领取，没有预先指定胜者。

| 阶段 | 本次完整运行 |
|---|---|
| 首次领取 | Codex 领取任务修订 2，去重、扣除退款、忽略作废记录，算出 3193 分 |
| 强制退出 | 模型已返回，测试在服务端处理完成请求前拦截请求，仅向持有租约的测试运行器发送 SIGKILL。租约剩余 292.6 秒，正文仍为 v1 |
| 等待 | 观察连接设为只读，每分钟核对租约和轮询活动。没有修改到期时间、撤权、主动交还或重新发布。跨授权冒用首次提交被拒 |
| 自动接管 | Claude 在租约自然到期后约 5 秒开始处理，以修订 3 独立核算，过期后 43.0 秒完成，任务修订变为 4 |
| 响应故障 | 服务端提交成功后，测试用 HTTP 503 替换首次成功响应。运行器使用完全相同的参数重试，收到重放回执，结果仍为 v2 |
| 最终核对 | 原授权的迟到提交被拒。增量读取只有一条追加，作者为 Claude 的授权，结果 3193 分。确认游标后没有新内容，标签、原分享链接及空队列符合预期。Claude 收到 SIGTERM 后正常退出 |

完整用例耗时 344.85 秒。两次推理只产生一次有效写入。该场景验证运行器在提交边界崩溃后的恢复。没有终止用户已有的 CLI 会话，也没有模拟模型推理中途退出、整机掉电或生产反代故障。故障拦截只存在于测试 HTTP 服务，独立 SDK 权限探测直接进入真实处理器。
