# syntax=docker/dockerfile:1
# 콘솔 UI: 결과물(dist)은 아키텍처와 무관하므로 빌더 아키텍처에서 한 번만 빌드한다.
FROM --platform=$BUILDPLATFORM node:22-alpine AS web
WORKDIR /web
COPY internal/console/web/package.json internal/console/web/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci
COPY internal/console/web .
RUN npm run build

# Go가 직접 크로스 컴파일하므로 빌드 단계는 항상 빌더 아키텍처에서 돈다 (QEMU 없음).
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG TARGETOS TARGETARCH VERSION=dev
# 빌드한 UI를 internal/console/web/dist 위에 마운트해 go:embed로 바이너리에 넣는다.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=bind,from=web,source=/web/dist,target=/src/internal/console/web/dist \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/krems3 ./cmd/krems3 \
 && mkdir /out/data

# CA 인증서·tzdata 포함, 셸 없음, uid 65532
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/krems3 /usr/local/bin/krems3
COPY --from=build --chown=65532:65532 /out/data /data
# SQLite 기본 경로(./krems3.db)가 /data/krems3.db가 된다
WORKDIR /data
VOLUME /data
# 9000: S3 API, 9001: 관리 콘솔 (UI + /api)
EXPOSE 9000 9001
ENTRYPOINT ["krems3"]
CMD ["serve", "-config", "/etc/krems3/krems3.yaml"]
