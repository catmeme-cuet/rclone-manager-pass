# rclone-manager-pass

给单用户、无持久卷的常驻 Docker PaaS 使用的 [RClone Manager Server](https://github.com/Zarestia-Dev/rclone-manager) 封装。容器启动时从私有 S3 恢复网盘连接和自动化配置，运行时按变化归档。**备份只包含配置，不包含网盘文件、容器本地文件和进行中的传输。**

## 快速部署

1. 创建一个私有 Bucket，分配独占的非空前缀。准备允许列举前缀、读写和删除其对象的 S3 密钥。不要给程序建桶权限。前缀必须只有一个写入实例，更新时先停旧容器，禁用滚动发布、自动扩容和休眠。
2. 复制 [环境变量模板](.env.example)，把实际密钥放入平台 Secret。用 `openssl rand -hex 32` 生成一次 `RCLONE_MANAGER_SECRET`，安全保留原值。它保护上游凭据并参与归档密钥校验。更换或丢失它会使现有版本无法恢复。
3. 部署镜像 `ghcr.io/catmeme-cuet/rclone-manager-pass:v0.10`，不添加卷和启动命令。平台入口使用 HTTPS，指向容器的 `PORT`，默认 8080。保留 60 秒停机时间，启动宽限期需考虑恢复下载和失败重试。镜像以 root 启动管理进程，再以 UID/GID 1000 运行 Web 服务。需要可写的临时文件系统。
4. 打开 Web UI 添加 Remote 或 Workflow。有终端时运行 `manager backup` 和 `manager backup verify`，确认首份配置可用后再做重建演练。只有日志和锁文件的初始状态会返回 `empty`，不会创建空归档。

**公网访问请先设认证。** 同时设置 `RCLONE_MANAGER_USER` 和 `RCLONE_MANAGER_PASS` 可启用上游认证。只填其中之一会启动失败。两项都留空时服务没有内置访问保护，应配置平台访问控制。任何可访问未受保护管理界面的人都可能读取、修改或删除网盘数据。

以下是可直接在平台填写的字段示例。B2 用户请从自己的 Bucket 页面复制区域和 S3 Endpoint，地址不带 Bucket 名。

```dotenv
S3_ENDPOINT=https://s3.example.com
S3_REGION=us-east-1
S3_BUCKET=private-backup
S3_PREFIX=rclone-manager
S3_ACCESS_KEY_ID=<key-id>
S3_SECRET_ACCESS_KEY=<key-secret>
RCLONE_MANAGER_SECRET=<stable-random-secret>
RCLONE_MANAGER_USER=<web-user>
RCLONE_MANAGER_PASS=<web-password>
```

如需本地试用，在仓库中执行 `cp .env.example .env`，填写后执行 `docker compose up -d`。示例只绑定宿主机 `127.0.0.1:8080`。容器内可用 `docker compose exec rclone-manager-pass manager backup list` 列举已存在的完整版本对。

## 运行与恢复

| 可选变量 | 默认值 | 用途 |
|---|---|---|
| `S3_FORCE_PATH_STYLE` | `true` | 仅支持虚拟主机寻址的服务改为 `false` |
| `PORT` | `8080` | Web 服务直接监听 0.0.0.0。上游提供 `/health`，不反映远端备份状态 |
| `TZ` | `Asia/Shanghai` | Cron 使用容器时区。归档版本按 UTC 命名 |
| `BACKUP_INTERVAL` | `3h` | 周期检查间隔，支持 `15m`、`6h` 等 Go 时长 |
| `BACKUP_RETENTION` | `3` | 最近有效版本数，正整数 |
| `RESTORE_VERSION` | 空 | 精确指定一个完整归档 ID，不带扩展名 |
| `LOG_LEVEL` | `info` | Manager 日志级别，可选 debug、info、warn、error |

管理进程用独立的 rclone 环境访问备份前缀，不向业务进程传递备份 S3 参数。只有成功列举并确认前缀为空时才首次启动。填错到另一个空前缀也会启动新实例。不要在备份目录放其他文件。

管理进程在内存中制作配置快照，比较复制前后的摘要。配置未变时跳过上传。压缩包和文件总内容各限 32 MiB，最多 8192 个文件。排除日志、缓存、锁和下载的程序。配置持续写入时可能需要重试，多个文件之间没有事务保证。归档用 HTTPS 上传并读回校验，先写 `backups/<ID>.tar.gz` 和同名 JSON，再更新 `latest.json`，最后清理旧版本。备份不额外加密，可能包含访问网盘的有效凭据。请限制 Bucket 和日志读取权限。

- **重建**。先停止旧实例，用原来的参数和镜像启动新容器。清单缺失时尝试从成对的归档重建。最新版本损坏时允许自动回退，密钥不匹配、访问失败或无可用版本时拒绝空启动。损坏对象和不完整上传可能保留，需要单独核对。
- **主动回退**。先用 `manager backup list` 查看 ID，用 `manager backup verify` 检查各版本。停止旧实例后设置 `RESTORE_VERSION` 并重建。确认业务后运行 `manager backup` 或等待成功提交新版本。确认新 ID 已写入清单后清除变量并重新部署。变量留在平台上会反复指定旧版本。
- **自动化**。恢复后继续按上游规则调度，包括启动触发器。旧归档中已删除的任务可能重新执行，尤其注意单向同步和移动。不会补跑错过的 Cron 或保证中断传输续跑。容器内临时文件、Bisync 历史和 VFS 待上传文件都可能丢失。
- **故障**。启动与周期备份失败后分别等待 5、15、45、135、405 秒再试。启动耗尽后非零退出，平台可能自动重启。运行中失败则保留本地配置，下一周期再试。S3 不可用时尽量不要销毁容器。停机时限时尝试保存，强杀会丢失未上传的变化，包括更新过的授权令牌。

## 版本与验收

`v0.10` 使用 [Server 0.3.8 源码](https://github.com/Zarestia-Dev/rclone-manager/tree/bcc49c35cbe5a4b49bfbda3c4b06acc8c7bdc65d) 和 [rclone 1.76.0](https://github.com/rclone/rclone/tree/v1.76.0)，从锁定摘要的官方镜像复制二进制。Web UI 内更新的二进制不随配置恢复。新镜像和旧归档的版本兼容性需单独核对，升级前请复制并保留整组清单与归档。

目标为 2 vCPU 和 1 GB 内存。引擎启动默认值为 `transfers=8`、`checkers=16`、`buffer-size=8M`、`max-buffer-memory=256M`。上游 Web UI 新建 Remote 时可能套用自己的 Backend Profile，包含 32M 和 2G 缓冲预设。请在保存前核对 Profile。任务及用户显式配置可以覆盖默认值。缓冲上限不限制整个容器，多任务和分块上传的内存可能叠加。跨网盘复制可能消耗平台出站流量。镜像不提供 FUSE 特权或额外协议端口。

此前的 `v0.1.0-alpha.1` 已在 amd64 服务器上通过 Garage v2.5.0 和内部 HTTPS 实测。删除无卷容器后，重建实例恢复了 Workflow 并读回 1 MiB 测试对象。运行中停止 Garage 后 Web 仍可用，恢复连接后自动提交并再次通过冷启动验证。

[GitHub Actions](https://github.com/catmeme-cuet/rclone-manager-pass/actions) 在 Linux amd64 上运行 Go 检查和临时 HTTPS S3 集成测试。测试限制容器为 2 CPU、1 GB，使用 rclone serve s3、临时凭据和缩短的检查周期。覆盖认证、创建测试 Remote、Workflow、真实对象读取、周期归档、去重、轮换、SIGTERM、无卷重建、指定版本、清单修复、损坏回退和启动时 S3 不可达。测试不覆盖真实 B2、网盘 OAuth、完整 Vault、长周期与高负载、ARM 原生服务运行。请先用可丢弃数据演练恢复。

开发检查运行 `go vet ./...`、`go test -race ./...`。Docker 验收运行 `docker build -t rcm:ci .` 和 `bash scripts/integration.sh rcm:ci`，需要 Linux Docker、Python 3、OpenSSL。详见 [设计文档](DESIGN.md) 和 [GPL-3.0 许可证](LICENSE)。本项目为独立封装，非上游官方发行版。
