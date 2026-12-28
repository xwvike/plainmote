# PostgreSQL 与 R2 配套备份

[English](backup.md) · [部署](deployment.zh-CN.md) · [D2](d2.zh-CN.md)

`pmbackup` 单独运行。支持当前 main 和已完成目录升级的 D2 数据库。它不启动网页服务，不初始化表结构，也不切换 D2 开关。已有的单独数据库备份仍有用途，但用过去的数据库配今天的桶可能缺少已被回收的对象。

## 准备

在能直连 PostgreSQL 和 R2 的备份机上安装与数据库主版本匹配的 `pg_dump`、`pg_restore` 和 Go 1.25 或更高版本。可在构建机执行以下命令，再只安装产物。网页镜像不包含这些工具。

```sh
go build -trimpath -o /usr/local/bin/pmbackup ./cmd/pmbackup
```

使用专用私有目录和加密卷。目录内含数据库、密文、可能的明文、对象键和分享记录。清单通过令牌密钥派生的独立 HMAC 密钥认证，**归档本身没有加密**。将整套备份加密后异地保存。单独保管与该套备份匹配的 `PLAINMOTE_TOKEN_KEY`，包括轮换前的旧密钥。不要把密钥、服务环境文件或生产凭据放进归档。只从受信任且不可被其他用户改写的目录恢复，数据库归档内包含可执行 SQL。

| 操作 | 必需环境变量 |
| --- | --- |
| 所有操作 | `PLAINMOTE_TOKEN_KEY` |
| 创建 | `DATABASE_URL`、`PLAINMOTE_BLOB_ENDPOINT`、`PLAINMOTE_BLOB_BUCKET`、`PLAINMOTE_BLOB_ACCESS_KEY`、`PLAINMOTE_BLOB_SECRET_KEY` |
| 恢复 | `RESTORE_DATABASE_URL`、`RESTORE_BLOB_ENDPOINT`、`RESTORE_BLOB_BUCKET`、`RESTORE_BLOB_ACCESS_KEY`、`RESTORE_BLOB_SECRET_KEY` |

两个连接串均使用 `postgresql://用户:密码@主机:端口/数据库?sslmode=verify-full` 格式，密码按 URL 编码。单主机直连，只接受 `sslmode` 查询参数。使用独立的应用数据库和默认 public 表结构。源账号需要完整逻辑导出和读取权限，源桶只需读取对象。恢复账号需要建表权限，目标桶需要列举、读取和条件写入权限。可分别设置 `PLAINMOTE_BLOB_REGION` 和 `RESTORE_BLOB_REGION`，默认 `auto`。不要在命令行输入密钥。

## 创建一套备份

先建立只对备份账号可见的父目录。升级前暂停写入、清理和打包，排空进行中的直传、加密转换、导出和迁移。正式切换前在空环境完成一次实际还原。

```sh
umask 077
set_dir="/srv/pmbackup/manual-$(date -u +%Y%m%dT%H%M%SZ)"
pmbackup create "$set_dir"
pmbackup check "$set_dir"
```

- 工具通过 [PostgreSQL 共享快照](https://www.postgresql.org/docs/17/app-pgdump.html) 将只读事务、数据库导出和对象清单绑定在一起。每个已发布的外部正文基础对象和冷包只下载一次。内联正文、追加尾部和热段随 PG 备份。未提交的临时上传、转换中的临时对象及等待回收的对象不复制，未完成操作需要重试。数据库角色、集群配置和服务密钥仍需独立保护。
- 工具从本地副本逐版读回正文，校验可用摘要、冷包、映射和分享令牌。没有原始整版摘要的正文只能建立本次基线。完成后才将同盘的 `.partial-*` 目录改名发布。已有目录不会覆盖。日常在线运行依赖已发布对象不可变，R2 不参与 PG 事务。并发删除导致需要的对象读不到时任务失败，保留旧备份后重试。强制断电留下的临时目录不能用于恢复。
- 整套保留 `database.dump`、`manifest.json`、`manifest.mac` 和全部 `.blob` 文件。离线 `check` 验证清单认证和所有已列文件的长度、SHA-256。完整恢复演练还会执行数据库还原、对象上传和应用读取路径校验。任何非零退出都要告警。

## 匿名分享

仅对匿名归属且没有未撤销、仍在有效期内的链接的资源应用到期清理规则。分享已被认领、普通账号文件的链接过期或仍有其他有效链接时，保留文件。没有有效链接的匿名资源不复制外部正文，原始数据库归档仍可能保留待清理的记录。不要单独将该归档上线。

例如，备份时一份匿名分享还剩 10 分钟。5 分钟后恢复会保留原令牌和原截止时间。次日恢复会在隔离库中清除该匿名记录并跳过对象上传。清单仍要求备份时有效的对象保持完整。归档内的副本不会随链接到期被改写，必须明确本地和异地的保留期限。如果要求到期即销毁所有副本，不应启用该保留策略。

## 隔离恢复

指定专用的新空数据库与新空桶，隔绝生产访问，停止目标环境所有服务。恢复不回退使用源连接信息。工具先验证归档，再拒绝非空目标。对象写入使用条件创建，遇到冲突立即停止。

```sh
pmbackup restore "$set_dir"
```

1. 在空库中执行 [pg_restore](https://www.postgresql.org/docs/17/app-pgrestore.html) 单事务还原，不导入原属主或 ACL。用备份时间和本地对象重算基线，再按恢复库当前时间清理已失效匿名分享。恢复前校准时钟。
2. 仅上传清理后仍引用的对象，再从新桶逐版读回。输出中 `content_sha256` 是备份时的摘要，`restored_sha256` 是处理到期后的摘要。后者可能因新增到期记录而改变。可让隔离环境的 `plainmote verify-storage --expect-sha256 "$RESTORED_SHA256"` 再次核对。没有分享的库无法通过分享记录验证密钥。
3. PG 与对象存储不能原子提交。失败时维持隔离，重新准备空目标，不要在残留副本上直接重试或删除源对象。恢复成功也不自动开放服务。另行核对备份后的删除、撤权、令牌、已确认写入和分享使用次数。无法确定的旧授权应在开放前失效。不得让旧版写入已启用 D2 的库。

## Linux 定时运行

将 [backup-daily.sh](../tools/backup-daily.sh) 安装到备份机，使用专用账号、Bash 4.3+、flock 和受保护的环境文件。通过现有调度器每天执行一次脚本，保留原有角色备份。先在测试目录跑通再启用。以下为环境文件中的非敏感配置示例。

```ini
PMBACKUP_ROOT=/srv/pmbackup/daily
PMBACKUP_RESERVE_KIB=2097152
PMBACKUP_KEEP=2
```

目录必须预先建立并仅供这一个部署使用。脚本防止重叠运行，按上次占用量估算后预留 2 GiB 空间。该估算不能替代独立磁盘或配额。默认 `PMBACKUP_KEEP=0` 不删除旧集。显式设置为 2 至 9999 后才轮换脚本管理的 `daily-时间戳` 目录。新旧清单和文件校验全部成功后才删除多余的旧集。密钥变更前先封存旧集并换目录。轮换不管理手工目录和异地副本。明确异地保留和告警，定期抽取异地副本恢复。

## 可重复演练

在仓库根目录执行 `tools/backup-drill.sh`。需要 Docker 和 Go，不需要生产凭据。脚本使用独立内网、临时 PostgreSQL 17 和 RustFS，覆盖快照期间并发追加、PG 内联和尾部、D2 热段和冷包、匿名分享到期与撤销、错误密钥、对象损坏、非空目标和恢复后继续写入。CI 也运行这个脚本。
