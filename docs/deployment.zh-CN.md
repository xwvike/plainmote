# PlainMote 部署

[English](deployment.md) | 简体中文

容器里只运行 PlainMote 服务本身。PostgreSQL、S3 兼容对象存储、TLS 和公网入口都在容器之外；容器内没有需要保留的数据，也不读取配置文件。

## 1. 获取镜像

每个版本都以公开镜像发布到 GitHub Container Registry，包含 `linux/amd64` 与 `linux/arm64`：

| 标签 | 指向 |
| --- | --- |
| `ghcr.io/xwvike/plainmote:v1.2.3` | 一个发布版本 |
| `ghcr.io/xwvike/plainmote:<commit>` | 构建所用提交哈希的前 12 位 |
| `ghcr.io/xwvike/plainmote:latest` | 最新的发布版本，只用于试用 |

部署时用版本标签、提交标签或镜像摘要，不要用 `latest`，否则无法确认正在运行的代码，也没法可靠回滚。摘要比标签更严格：标签可以被移动，摘要始终指向同一份内容。查询摘要：

```bash
docker buildx imagetools inspect ghcr.io/xwvike/plainmote:v1.2.3
```

在服务器的 `.env` 中固定：

```dotenv
PLAINMOTE_IMAGE=ghcr.io/xwvike/plainmote@sha256:DIGEST
```

镜像由仓库的 [发布工作流](../.github/workflows/release.yml) 在 GitHub Actions 中构建，附带签名的构建来源证明。核对镜像确实由该工作流构建：

```bash
gh attestation verify oci://ghcr.io/xwvike/plainmote@sha256:DIGEST --owner xwvike
```

镜像的 OCI 标签记录了源码仓库、版本和完整提交哈希：

```bash
docker image inspect ghcr.io/xwvike/plainmote:v1.2.3 --format '{{json .Config.Labels}}'
```

### 发布版本

给 `main` 上已推送的提交打标签并推送：

```bash
git tag v1.2.3
git push origin v1.2.3
```

工作流发布 `v1.2.3` 和提交标签；版本号不带 `-rc.1` 这类后缀时，同时更新 `latest`。运行摘要里给出可写入 `.env` 的镜像摘要。手动运行工作流只发布提交标签。工作流只使用仓库自己的 `GITHUB_TOKEN`，不持有任何服务器的凭据。首次发布后，到 GitHub 上该包的设置里确认它是公开的；私有包需要每台服务器先登录才能拉取（见第 3 节）。

### 自行构建

在仓库根目录为当前机器的架构构建镜像，例如修改过的版本：

```bash
test -z "$(git status --porcelain)" || { echo 'working tree is not clean'; exit 1; }
VERSION="$(git rev-parse --short=12 HEAD)"
docker buildx build \
  --load \
  --build-arg VERSION="$VERSION" \
  --build-arg REVISION="$(git rev-parse HEAD)" \
  --tag "plainmote:$VERSION" \
  .
```

- 在其他机器上为 x86 服务器构建：加 `--platform linux/amd64`。
- 推送双架构镜像到自己的镜像仓库：把 `--load` 换成 `--push --platform linux/amd64,linux/arm64`，标签用该仓库的地址。
- 不用镜像仓库：导出后传到服务器，导入后把 `PLAINMOTE_IMAGE` 设为 `plainmote:VERSION`。

```bash
docker save "plainmote:$VERSION" | gzip > "plainmote-$VERSION.tar.gz"
gzip -dc "plainmote-$VERSION.tar.gz" | docker load    # 在服务器上
```

部署修改过的代码时，按 AGPL-3.0 要求把 `PLAINMOTE_SOURCE_URL` 指向修改后的源代码；发布到 GHCR 时，还要修改 `Dockerfile` 中的 `org.opencontainers.image.source` 标签，GHCR 据此把镜像关联到仓库。

## 2. 准备外部服务

### PostgreSQL

创建单独的数据库和账号，连接地址带上 TLS 参数：

```text
postgres://plainmote:PASSWORD@postgres.example.com:5432/plainmote?sslmode=require
```

密码中的 `@`、`:`、`/` 等字符要做 URL 编码。服务启动时执行内嵌的 `schema.sql`，所以数据库账号需要连接、建表、建索引和读写权限。项目仍在快速迭代，不提供旧 schema 的自动迁移；升级前先查看 schema 变更并备份数据库。

### S3 或 Cloudflare R2

提前创建 Bucket，给服务的凭据授予该 Bucket 的读、写、删对象权限。Cloudflare R2 的端点是 `https://ACCOUNT_ID.r2.cloudflarestorage.com`，区域为 `auto`。Bucket 不需要公开访问，所有内容都由 PlainMote 按分享规则读取后转发。

### GitHub OAuth App

在 GitHub 创建一个单独的 OAuth App：

- Application name：`PlainMote`
- Homepage URL：`PLAINMOTE_PUBLIC_URL`
- Authorization callback URL：`PLAINMOTE_PUBLIC_URL/auth/github/callback`

GitHub 授权页显示的名称来自这个 App。最好由项目或组织账号持有；用个人账号创建时，GitHub 可能在授权信息中显示该账号。

### Google OAuth 客户端

Google 登录是可选的，可以和 GitHub 同时用，也可以单独用。在 Google Cloud Console 的 Google Auth Platform 中：

1. **品牌（Branding）**：填写应用名称、支持邮箱、首页（`PLAINMOTE_PUBLIC_URL/about`）、隐私政策（`/privacy`）和服务条款（`/terms`），并把域名加入已授权网域。该域名要在同一 Google 账号的 Search Console 中完成验证。这几个页面只在设置了 `PLAINMOTE_CONTACT_EMAIL` 后存在。
2. **受众（Audience）**：选 External。测试状态下只有列出的测试用户能登录，发布到正式环境后对所有人开放。
3. **数据访问（Data access）**：只添加 `openid` 和 `.../auth/userinfo.profile`。PlainMote 不请求邮箱或其他权限，这两个范围不需要应用验证。
4. **客户端（Clients）**：新建 Web 应用类型的客户端，重定向 URI 为 `PLAINMOTE_PUBLIC_URL/auth/google/callback`。Client Secret 只在创建时显示一次。
5. 可选：提交品牌验证，通过后同意页显示应用名称。

账号按 Google 账号 ID（`sub`）识别。用 GitHub 和用 Google 创建的账号相互独立，所有者可以在设置的“登录方式”中绑定另一种。

### 注册

`PLAINMOTE_REGISTRATION_MODE` 决定没登录过的 GitHub 或 Google 账号能否创建账号，默认 `closed`。已有账号不受影响，改完重启即可。新部署时先设为 `open`，登录创建自己的账号，不需要别人注册的话再改回 `closed`。

一种登录方式只有在 Client ID 和 Secret 都设置时才提供；缺一项时不显示对应按钮，启动日志里会说明。两种方式都不完整时，服务不启动。

## 3. 配置部署目录

服务器只需要 `compose.yaml` 和 `.env`，不需要源码：

```text
/opt/plainmote/
  compose.yaml
  .env
```

复制 [`.env.example`](../.env.example) 为 `.env`，填好必填项，并把镜像固定到某个版本或摘要（见第 1 节）。

### 环境变量

所有配置都来自环境变量，启动时校验；缺失或不合法时服务直接退出。

必填：

| 变量 | 作用 |
| --- | --- |
| `DATABASE_URL` | PostgreSQL 连接地址 |
| `PLAINMOTE_PUBLIC_URL` | 对外的 HTTP(S) origin，用于生成分享地址和 OAuth 回调地址 |
| `PLAINMOTE_BLOB_ENDPOINT` | S3 兼容服务端点 |
| `PLAINMOTE_BLOB_BUCKET` | Bucket 名称 |
| `PLAINMOTE_R2_ANALYTICS_TOKEN` | 可选。管理端查询 R2 桶指标使用的 Cloudflare Account Analytics Read 令牌，授权范围限定在桶所属账户。 |
| `PLAINMOTE_BLOB_ACCESS_KEY` | Access Key ID |
| `PLAINMOTE_BLOB_SECRET_KEY` | Secret Access Key |
| `PLAINMOTE_TOKEN_KEY` | 32 字节的 Token 加密密钥（64 位十六进制或 Base64），见下文 |

可选：

| 变量 | 默认值 | 作用 |
| --- | --- | --- |
| `PLAINMOTE_LISTEN` | `:8964` | HTTP 监听地址 |
| `PLAINMOTE_BLOB_REGION` | `auto` | S3 区域 |
| `PLAINMOTE_TRUSTED_PROXIES` | 空 | 可信代理的 IP 或 CIDR，逗号分隔（见第 5 节） |
| `PLAINMOTE_VISITOR_LOCATION` | 空 | 设为 `cloudflare` 时，按 Cloudflare 的位置请求头在访问记录中记下访问者的大致位置（见第 5 节） |
| `PLAINMOTE_SESSION_TTL` | `720h` | 登录会话有效期 |
| `PLAINMOTE_MCP_COLLABORATION` | `false` | 启用 [MCP 文件协作](mcp.zh-CN.md)。 |
| `PLAINMOTE_APPEND_COMPACTION` | `false` | 后台合并静置的追加记录。 |
| `PLAINMOTE_D2` | `false` | 全库永久启用 UTF-8 文本增量版本和冷数据打包。先阅读 [D2 迁移手册](d2.zh-CN.md)。 |
| `PLAINMOTE_INLINE_TEXT` | `false` | 将新写入的非空 UTF-8 小文本（最多 64 KiB）存入 PostgreSQL。开启前阅读下方回滚说明。 |
| `PLAINMOTE_MAX_CONTENT_MIB` | `10` | 单份内容的大小上限 |
| `PLAINMOTE_LOG_RETENTION` | `720h` | 访问记录保留时长，`0` 表示一直保留 |
| `PLAINMOTE_REGISTRATION_MODE` | `closed` | 是否开放新账号注册：`open` 或 `closed` |
| `GITHUB_CLIENT_ID`、`GITHUB_CLIENT_SECRET` | 空 | GitHub OAuth App；GitHub 与 Google 至少配置一个 |
| `GOOGLE_CLIENT_ID`、`GOOGLE_CLIENT_SECRET` | 空 | Google OAuth 客户端；只请求名称和头像，不获取邮箱 |
| `PLAINMOTE_ANONYMOUS` | `false` | 是否允许不登录直接在首页或 `/paste` 快速分享；每个地址（IPv6 按 /64 计）每小时最多 120 个，每天合计不超过 256 MiB |
| `PLAINMOTE_OPERATOR` | 空 | 运营者名称，显示在关于、隐私政策和服务条款中 |
| `PLAINMOTE_CONTACT_EMAIL` | 空 | 联系邮箱；设置后才有关于、隐私政策、服务条款和联系页面 |
| `PLAINMOTE_SOURCE_URL` | 本仓库地址 | 每页底部“源代码”链接的地址；部署修改过的版本时，按 AGPL 要求指向修改后的源代码 |
| `PLAINMOTE_ADMIN_KEYS` | 空 | 允许调用管理接口的 Ed25519 公钥，Base64，逗号分隔；不设置则没有管理接口 |
| `PLAINMOTE_ADMIN_ORIGINS` | 空 | 允许在浏览器中跨站调用管理接口的管理页面来源，逗号分隔 |
| `PLAINMOTE_INDEXNOW_KEY` | 空 | [IndexNow](https://www.indexnow.org) 密钥，8 至 128 位字母、数字或连字符（`openssl rand -hex 16`）；设置后在 `/<key>.txt` 提供密钥文件，服务每次启动时把公开页面提交给 Bing 等支持 IndexNow 的搜索引擎 |

### 密钥与页面

生成 Token 加密密钥：

```bash
openssl rand -hex 32
```

`PLAINMOTE_TOKEN_KEY` 要长期备份，所有副本使用同一个值。它不能随意轮换：丢失或更换后，数据库里已有的分享 Token 都无法解密。

管理接口需要设置 `PLAINMOTE_ADMIN_KEYS` 和 `PLAINMOTE_ADMIN_ORIGINS`，密钥生成和管理页面见 [管理](admin.zh-CN.md)。私钥不要放在服务器上。

对外公开的实例应设置 `PLAINMOTE_CONTACT_EMAIL`（以及可选的 `PLAINMOTE_OPERATOR`），以提供隐私政策、服务条款、关于和联系页面。Google 等 OAuth 服务商审核时要求这些页面位于已验证的域名下：`/about` 可作应用首页，`/privacy` 和 `/terms` 分别作隐私政策和服务条款地址。

限制 `.env` 的读取权限：

```bash
chmod 600 .env
```

镜像如果是私有包，先在服务器上登录镜像仓库；GHCR 用带 `read:packages` 权限的 Token：

```bash
printf '%s' "$GHCR_TOKEN" | docker login ghcr.io -u USER --password-stdin
```

## 4. 启动与核验

先检查 Compose 展开后的配置。这条命令只做检查；展开结果含有密钥，不要保存到日志或发给别人：

```bash
docker compose config --quiet
```

拉取并启动：

```bash
docker compose pull
docker compose up -d --remove-orphans
docker compose ps
```

服务默认只发布在宿主机的 `127.0.0.1:8964`。在宿主机上检查：

```bash
curl --fail --silent --show-error http://127.0.0.1:8964/healthz
docker compose logs --tail=100 plainmote
```

`/healthz` 返回 `ok` 只说明 HTTP 进程在响应。PostgreSQL 在启动时已经连上并执行了 schema；验证对象存储时，请创建、读取并永久删除一份确实写入存储桶的测试资源。开启小文本内联后，可选用大于 64 KiB 且不超过文件上限的文件。移入回收站不会立即清除对象。

## 5. 公网入口

PlainMote 只提供 HTTP，不处理 TLS。用 Cloudflare Tunnel 接入 Cloudflare，把公网 HTTPS 转发到 `127.0.0.1:8964`，并保留 `Host` 和 `X-Forwarded-Proto`。服务从 Cloudflare 设置的 `CF-Connecting-IP` 读取客户端 IP，所以前面不能再放其他代理：会原样转发客户端请求头的代理，等于让访问者自己决定被记录和被限流的 IP。

`PLAINMOTE_TRUSTED_PROXIES` 只填与服务直接相连的代理地址，不要因为是私网就信任整个网段。留空时不读取任何转发头，访问记录里的来源 IP 都是代理自身的地址。用 Docker 或 Tunnel 时，服务看到的直连地址可能是网桥网关：部署后打开一个分享链接，访问记录里出现的来源 IP 就是要填的值；填好后再打开一次，确认记录变成了真实客户端 IP。这个值填错时，代理后的所有客户端在按 IP 限流时都算作同一个地址，一个人的失败尝试会连累所有人；未列入的直连地址发来 `CF-Connecting-IP` 或 `X-Forwarded-For` 时，服务会在日志里提示一次。

在 Cloudflare 中还要：

1. 对 `/paste` 开头的路径（包括 `/paste/encrypted`）设置写入限流。开放匿名分享时必须设置。
2. 对 `/oauth/register`、`/oauth/token` 和 `/mcp` 设置限流。服务自身已按 IP（IPv6 按 /64 计）及 MCP 授权限流；入口层限流可以在流量到达服务之前拦下。
3. 按需对 `/d/*` 设置访问限流，但不要启用 `Cache Everything`。
4. 保留服务发出的 `Cache-Control: no-store`，避免边缘缓存绕过撤销和次数限制。
5. 不要再把容器端口直接暴露到公网，否则会出现一个绕过 Tunnel 和限流的入口。
6. 可选：在 Cloudflare 控制台（Rules → Settings）开启托管转换“Add visitor location headers”，并设置 `PLAINMOTE_VISITOR_LOCATION=cloudflare`，访问记录会显示 Cloudflare 按 IP 估算的国家或地区、省级行政区和城市，隐私政策也会相应说明。位置请求头只从 `PLAINMOTE_TRUSTED_PROXIES` 所列地址读取，该列表为空时服务拒绝启动。开启前的记录没有位置。

## 6. 升级与回滚

修改 `.env` 中的 `PLAINMOTE_IMAGE`，然后执行：

```bash
docker compose pull
docker compose up -d --remove-orphans
curl --fail --silent --show-error http://127.0.0.1:8964/healthz
```

查看启动日志，再实际登录、读取一份资源、打开一个分享链接。回滚时把 `PLAINMOTE_IMAGE` 改回之前的版本或摘要，执行同样的命令。

schema 目前不保证向后兼容。新版本写入了旧版本不认识的数据时，只换回旧镜像并不算完整回滚，所以每次发布前都要备份 PostgreSQL。存放在 S3/R2 的内容也应开启服务商的版本控制或备份。

## 7. 运行约束

- 容器以 UID/GID `65532` 运行，根文件系统只读，只挂载临时的 `/tmp`。
- 收到 SIGTERM 后，服务最多用 10 秒关闭 HTTP；Compose 给出 15 秒退出时间。
- 每个进程最多保持 max(4, CPU 核数) 个 PostgreSQL 连接，可在 `DATABASE_URL` 中用 `pool_max_conns` 调整，例如 `?pool_max_conns=10`。
- 服务不做边缘防护；匿名写入和公开交付的防滥用规则要在入口层配置。`/d/*`、登录页和资源页都不能被 CDN 缓存。
- 多副本必须共享 PostgreSQL、S3/R2 和同一个 `PLAINMOTE_TOKEN_KEY`。以下状态只在单个进程的内存中：MCP、分享链接写入和免登录快速分享的限流计数、管理接口的认证失败计数、管理请求已用过的 nonce。因此多副本时限流按副本分别计算，一个已签名的管理请求在有效期内可能被重放到另一个副本。需要多副本时，在入口层补充限流，并把 `/_admin/` 固定路由到同一个副本。

## 8. 时间

数据库用 `timestamptz` 保存时间。建议把 PostgreSQL 的 `timezone` 和 `log_timezone` 都设为 `UTC`，避免日志和手工查询混用本地时区；宿主机的时区不影响服务。页面输出 UTC 时间，由浏览器按自己的时区和界面语言显示；禁用 JavaScript 时直接显示 UTC。

## 9. 磁盘、日志与备份

PostgreSQL 没有适合生产使用的“数据库最大容量”设置。给数据目录加硬配额会让写入在配额耗尽时遇到 `ENOSPC`，可能中断事务、检查点和 WAL 写入。应该监控下面几项，在还有余地时告警：

```sql
SELECT pg_size_pretty(pg_database_size(current_database()));
```

```bash
du -sh /path/to/postgres/data
df -h /
journalctl --disk-usage
```

数据库的逻辑大小不含 WAL、表膨胀、容器日志和备份，只看 SQL 结果不够。以约 20 GiB 的根分区为例，可以从下面的阈值开始，再按增长速度调整：

- 数据库逻辑大小：3 GiB 警告，4 GiB 严重。
- PostgreSQL 数据目录：4 GiB 警告，5 GiB 严重。
- 根分区可用空间：低于 3 GiB 警告，低于 1.5 GiB 严重。

访问记录默认保留 30 天（`PLAINMOTE_LOG_RETENTION`）。普通 `VACUUM` 让删除后的空间可以复用，但不会立刻把文件缩小、把空间还给系统；不要把定期 `VACUUM FULL` 当作日常清理，它会锁表并临时占用额外磁盘。

Compose 已把每个容器的日志限制为 3 个文件、每个 10 MiB。宿主机的 journald 也要设置 `SystemMaxUse` 和 `SystemKeepFree`，否则系统日志仍可能占满根分区。

新备份请按[PostgreSQL 与 R2 配套备份](backup.zh-CN.md)创建并在空环境恢复。匿名分享可能在备份后到期，恢复后请使用清理后的摘要复查。

数据库至少每天执行一次 `pg_dump -Fc`，并用 `pg_restore --list` 确认备份可读。和数据库在同一块磁盘上的备份只能应对误删和逻辑损坏，应对不了磁盘或 VPS 丢失；生产备份还要用单独的凭据复制到另一台机器或独立的对象存储。

恢复后先在隔离副本上使用匹配的对象和令牌密钥执行[只读备份校验](d2.zh-CN.md#只读校验备份)，并与可信源的结果比对。

## 小文本存储和回滚

默认继续使用对象存储。开启 PLAINMOTE_INLINE_TEXT 后，普通资源通过应用创建、改写正文或恢复版本时，符合条件的小文本和对应元数据在同一事务内写入。直传对象、加密内容、快速分享和原有文件不会自动迁移。存储配额与历史保留策略不变。开启前检查数据库磁盘、WAL 和备份余量。数据库及其备份可能包含明文正文，请限制访问。

先备份数据库与对象存储，在全部实例升级后再开启。关闭开关只影响后续写入，新版仍能读取已入库的正文。旧版无法读取这些正文，不能直接降级。回滚应用时优先保留兼容读取的版本。若必须恢复升级前的备份，需同时恢复匹配的对象，另行保全和核对备份之后的写入。

### 按批迁移正文

**本节中的 inline 和 object 命令仅限尚未启用 D2 的数据库。启用后只允许迁入 D2。**

迁移命令使用当前镜像和服务环境，作用于整个数据库的所有账号。先备份数据库和对应对象，核对目标桶和磁盘余量。用兼容版本启动一次以完成建表，然后在维护时段停止所有应用实例，排空下载和导出，保留数据库和对象存储在线。迁移会替换物理键，持有旧键的读取可能失败。命令自身不会启动 Web 服务或初始化数据库。

```sh
docker compose run --rm --no-deps plainmote migrate-storage --to inline --limit 25
docker compose run --rm --no-deps plainmote migrate-storage --to inline --limit 25 --apply
```

第一行只读预览本批候选数量和字节数，不下载正文。第二行逐份提交。批量上限为 1 到 1000，默认 100。重复执行并核对输出，直到同方向预览显示 batch_candidates=0。每个当前版本或历史版本算一份。失败时停止，已完成的迁移保留。排查原因后重新预览即可续跑。进程中断或提交结果不明时以重查结果为准。

- inline 选择在用普通资源及其历史中符合条件的 UTF-8 文本，包括符合条件的既有直传正文。跳过匿名、快速分享、下架、回收站和加密资源。执行时验证大小、已有 SHA-256 和编码。没有旧摘要的内容只能校验大小与编码。旧对象由服务恢复后按正常流程回收。
- object 将所有仍引用 PostgreSQL 正文的当前和历史版本迁回对象存储，包含回收站。写入新键并回读比对后再提交。回迁前将所有实例的 PLAINMOTE_INLINE_TEXT 设为 false。替换两条示例命令中的 inline 为 object，执行至候选数为零，确认无误后再考虑降级。其他数据库变更的兼容性仍需单独检查。
- 迁移保留版本、时间、分享和配额。恢复服务后检查分享、历史下载和存储对账。参考[本地压测](storage-load.md)评估高频整份改写的成本。

### D2 升级

本版本需要 PostgreSQL 14 或更新版本。即使开关关闭，也不再自动裁剪历史，用户配额只计算当前版本。以下合并阈值适用于旧格式。回执限制对两种格式均生效。迁移前请先按 [D2 操作手册](d2.zh-CN.md) 检查备份和兼容性，禁止直接运行会裁剪历史的旧服务。

### 旧格式追加数据

追加正文始终存入 PostgreSQL，与小文本开关独立。每个文件上限为配置的内容上限与 10 MiB 中较小者。未合并的追加记录（含历史和回收站）每个账号最多 5 万条、32 MiB，全库最多 20 万条、128 MiB。达到限制返回 413。还需为索引、回执、WAL 和备份留出磁盘空间。

全库另设 20 万条幂等回执上限，合并后回执继续保留，满额时拒绝新增（413），仍可重试已有请求。定时清理器每小时清除超过 24 小时的回执。可用 `SELECT entries FROM append_receipt_usage` 和 `SELECT entries,bytes FROM append_usage WHERE scope=''` 检查余量。

#### 可选后台合并

所有实例升级后可设置 `PLAINMOTE_APPEND_COMPACTION=true`，默认关闭。按 2 GiB 内存、20 GiB 磁盘的单机预算设计，无需增加服务。参考[本地压测](storage-load.md)。

- 每分钟最多认领一个当前或历史版本。静置 5 分钟且累积至少 512 条或 256 KiB 时合并，静置 24 小时后的小批量也会合并。跳过回收站、下架、停用账号、加密和快速分享。持续写入可能先触及限额，需暂停写入等待合并。回收站仍计费。
- 开启内联时，符合条件且合并后不超过 64 KiB 的文本写入 PostgreSQL。其他正文整份上传新对象并回读校验。发布时再次检查版本和权限状态。冲突时保留原数据，稍后重选。版本、时间、游标和分享链接不变。在途读取可在两分钟内按旧快照续读。
- 单次合并限时 45 秒，发布锁等待上限 500 毫秒。失败时该实例等待 5 分钟，查看服务日志中的 `append compaction`。关闭开关并重启即可停止调度。合并不保证文件系统立即释放空间，仍需监控数据库、WAL 和备份。不要依赖自动合并完成降级。

可写分享链接的追加功能独立于 MCP 开关。维护前停止所有写入并排空请求。D2 启用后，旧追加合并任务也会写入 D2。故障恢复须使用兼容 D2 的版本。

### MCP 账号授权

新授权覆盖整个账号。已有文件夹授权保持原范围，无需迁移。所有实例使用相同的 `PLAINMOTE_TOKEN_KEY`。切换前排空旧实例，避免混用两个版本的授权表单。更新期间遇到失效的表单，需从应用重新发起授权。旧表单不会被视为同意整个账号的访问。

关闭协作开关仍可使用普通 MCP 工具。降级到不支持文件夹授权的版本前，请检查原文件夹授权创建的公开链接，并撤销不应继续生效的链接。详见[账号授权](mcp.zh-CN.md#账号授权)。

### 从支持个人访问令牌的版本升级

本版本移除 `/api/v1/`，原地址返回 404。检查依赖个人令牌的脚本。单文件读写可使用[分享链接](share-links.zh-CN.md)，账号级管理可使用网页或 [MCP](mcp.zh-CN.md)。删除旧配置项 `PLAINMOTE_APPEND_API`，保留 `PLAINMOTE_TOKEN_KEY`。

先备份数据库并停止所有旧实例，再启动新版。首次初始化会删除 `api_tokens` 表及其中的个人令牌，旧实例无法继续使用这张表。仅回滚镜像不会恢复这些令牌。MCP 授权、网页会话、分享链接和 `/_admin/v1/` 的签名认证保持独立。
