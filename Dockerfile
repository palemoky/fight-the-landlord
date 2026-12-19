# 定义构建参数，设置一个默认值（以防本地直接 docker build 时没有传参）
ARG GO_VERSION=1.26
ARG VERSION=dev

# 构建阶段
FROM golang:${GO_VERSION}-alpine AS builder

WORKDIR /app

# 复制 go mod 文件
COPY go.mod go.sum ./
RUN go mod download

# 复制源代码
COPY . .

# 在构建阶段重新声明 ARG 以便在 RUN 中使用（FROM 之前的 ARG 不会自动透传到阶段内）
ARG VERSION

# 构建服务端二进制（CGO 关闭，产出静态二进制），注入版本号
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-w -s -X main.version=${VERSION}" -o /server ./cmd/server

# 运行阶段：distroless static 自带 ca-certificates 和时区数据，无 shell，nonroot 标签默认非 root 运行
FROM gcr.io/distroless/static-debian13:nonroot

WORKDIR /app

# 时区设为 UTC（Go 内建，无需 zoneinfo / tzdata）
ENV TZ=UTC

# 从构建阶段复制二进制文件
COPY --from=builder /server /app/server

# 复制配置文件
COPY config.yaml /app/config.yaml

# 暴露端口
EXPOSE 1780

# 运行镜像无 shell / wget，健康检查由二进制自带的 -health 模式完成
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/app/server", "-health"]

# 运行服务
CMD ["/app/server"]
