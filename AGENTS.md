# rclone-manager-pass

本文件适用于整个仓库。以下路径和命令均相对仓库根目录。项目用 Go 封装上游 RClone Manager Server，供单实例、无持久卷的 Linux PaaS 使用。S3 只备份管理配置，网盘文件由各自的存储服务保存。

## 从哪里改

- `cmd/manager/` 负责 PID 1、环境校验、启动恢复、信号处理和本地 CLI。Web 端口和 `/health` 由上游直接提供。CLI 通过 Unix socket 请求 PID 1 串行处理备份。
- `internal/snapshot/` 负责配置摘要、快照、归档校验与目录替换。修改范围时，核实上游实际写入的 Profile 路径。新实例可能只有日志和锁文件，尚无 `settings.json`。
- `internal/backup/` 负责版本、清单、恢复和轮换。`internal/storage/` 用独立的 rclone 进程访问私有 S3。调整归档格式或恢复流程前，先读 `DESIGN.md` 第 5～7 节，检查旧归档兼容性和失败路径。
- 升级上游时核对 `Dockerfile` 的镜像摘要、二进制版本、启动日志和归档兼容检查。用户可见的参数变更同步更新 `.env.example`、`README.md` 和适用的 `compose.yaml` 配置。

## 保持恢复行为可预测

- 一个 S3 前缀只有一个写入实例。先停旧实例再启动新实例，最终镜像保持无卷。备份凭据只传给备份子进程，测试使用临时密钥和独立前缀。
- 仅成功列举且前缀为空才允许首次启动。清单丢失时检查成对的归档和元数据。仅确认损坏时自动回退。权限、网络或密钥错误应报告失败。指定 `RESTORE_VERSION` 时严格恢复该版本。
- 回读校验新归档和元数据后提交 `latest.json`，再清理过期版本。提交失败要保留原成功摘要和可恢复的旧数据。启动重试与运行期备份失败分开处理，停机同步受总时限约束。
- 回退可能重新触发旧工作流。用无破坏性的测试任务验证，恢复后检查业务对象能否读回。

## 验证与发布

从 `go.mod` 确认 Go 版本。修改 Go 文件后运行 `gofmt` 和相关包测试，例如 `go test ./internal/backup`。CI 执行 `go vet ./...` 和 `go test -race ./...`。

涉及镜像、启动或持久化时，在有 Docker、Python 3 和 OpenSSL 的 Linux 环境运行以下命令，或核对对应提交的 Actions 结果。

```sh
docker build -t rcm:ci .
bash scripts/integration.sh rcm:ci
```

`scripts/integration.py` 使用临时 HTTPS S3 和测试 Remote 验证删容器重建。区分 CI 结果、真实存储验证和架构构建。发布时核对 `README.md` 与 `compose.yaml` 的版本。合并后推送获准的 `v*` 标签，`.github/workflows/ci.yml` 会将标签注入 Manager，并在测试通过后发布 GHCR 镜像。核对匿名读取、索引摘要和两个 Linux 架构。
