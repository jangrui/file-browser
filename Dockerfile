# 多架构镜像：在构建机原生架构下编译前端与 Go（交叉编译），仅运行层按目标架构拉取；由 GitHub Actions 构建。
FROM --platform=$BUILDPLATFORM node:26-bookworm-slim AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags "-s -w -X filebrowser/internal/core.Version=${VERSION}" \
    -o /out/filebrowser ./cmd/filebrowser

FROM debian:bookworm-slim AS runtime
RUN apt-get update \
    && apt-get upgrade -y --no-install-recommends \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY --from=builder --chmod=0755 /out/filebrowser /usr/local/bin/filebrowser
WORKDIR /app
USER root
EXPOSE 8080 2022
VOLUME ["/data", "/state", "/uploads"]
ENTRYPOINT ["filebrowser"]
CMD ["serve", "--config", "/etc/filebrowser/config.yml"]
