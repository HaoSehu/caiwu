# 多阶段构建 → distroless 运行时，非 root 用户
#
# 硬规则（《重构任务文档》第二节）：
#   - 镜像：多阶段构建 → distroless 运行时，非 root 用户
#   - 构建注入版本：-ldflags -X ...version.Version/Commit/BuildTime
#   - 密钥不得进镜像

# ── 构建阶段 ──
FROM golang:1.26-bookworm AS builder

WORKDIR /src

# 先用 go.mod/go.sum 拉依赖，最大化层缓存
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

ENV CGO_ENABLED=0 GOOS=linux

RUN go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildTime=${BUILD_TIME}" \
      -o /out/api ./cmd/api && \
    go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildTime=${BUILD_TIME}" \
      -o /out/worker ./cmd/worker && \
    go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildTime=${BUILD_TIME}" \
      -o /out/scheduler ./cmd/scheduler && \
    go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildTime=${BUILD_TIME}" \
      -o /out/vnc-relay ./cmd/vnc-relay && \
    go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildTime=${BUILD_TIME}" \
      -o /out/etl ./cmd/etl

# ── 运行阶段（distroless，无 shell、无包管理器）──
FROM gcr.io/distroless/static-debian12:nonroot

# distroless 自带 nonroot 用户（uid 65532）
USER nonroot:nonroot

WORKDIR /app

COPY --from=builder /out/api          /app/api
COPY --from=builder /out/worker       /app/worker
COPY --from=builder /out/scheduler    /app/scheduler
COPY --from=builder /out/vnc-relay    /app/vnc-relay
COPY --from=builder /out/etl          /app/etl

# 迁移文件随镜像分发（迁移在容器内执行，不依赖宿主机）
COPY --from=builder /src/db/migrations /app/db/migrations

EXPOSE 8080

# 默认入口是 api；其他进程用 command 覆盖
ENTRYPOINT ["/app/api"]
