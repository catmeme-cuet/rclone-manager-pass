# syntax=docker/dockerfile:1

# 官方双架构索引（linux/amd64、linux/arm64），内含 Server v0.3.8 和 rclone v1.76.0。
# 镜像提交 bcc49c3 与 server-v0.3.8 的差异仅在 backend/Cargo.lock。
FROM ghcr.io/zarestia-dev/rclone-manager:sha-bcc49c3@sha256:988b5eb7a4ace238df02ba64e9b320718d73f0a216e0ff65cd7ce2d301075fc2 AS upstream

# 在构建平台运行 Go 工具链，按目标平台交叉编译。
FROM --platform=$BUILDPLATFORM golang:1.26-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS builder
WORKDIR /src
COPY go.mod go.sum* ./
COPY cmd/manager/ ./cmd/manager/
COPY internal/ ./internal/
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
    go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=${VERSION}" \
    -o /usr/local/bin/manager ./cmd/manager

# 独立运行层，避免继承上游的匿名卷、启动脚本和健康检查。
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
RUN apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        ca-certificates curl fuse3 libgcc-s1 tzdata util-linux \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 1000 rclone-manager \
    && useradd --uid 1000 --gid 1000 --create-home --home-dir /home/rclone-manager \
        --shell /usr/sbin/nologin rclone-manager

WORKDIR /app
# 备份和默认业务命令共用此固定版本的 rclone，配置由 Manager 分别提供。
COPY --from=upstream /usr/local/bin/rclone-manager-server /usr/local/bin/rclone /usr/local/bin/
RUN test "$(rclone-manager-server --version | head -n 1)" = 'rclone-manager-server v0.3.8' \
    && test "$(rclone version | head -n 1)" = 'rclone v1.76.0'
COPY --from=builder /usr/local/bin/manager /usr/local/bin/manager

# Manager 准备 /srv/rcm/data 和 /srv/rcm/config，设置业务环境并以 1000:1000 启动 Server。
USER 0:0
ENTRYPOINT ["/usr/local/bin/manager"]
