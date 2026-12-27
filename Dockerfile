FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
ARG APP_VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN go test ./...
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags "-s -w -X github.com/ofstudio/stroller/internal/config.version=${APP_VERSION}" \
    -o /build/stroller ./cmd/stroller

FROM python:3.13-slim-trixie

RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates ffmpeg && \
    rm -rf /var/lib/apt/lists/* && \
    pip install --no-cache-dir streamlink

# Determine host UID:GID (rootless or rootful):
#   pgrep -x dockerd | xargs -I@ awk '$1<=10001 && 10001<$1+$3 {print $2+10001-$1}' /proc/@/uid_map /proc/@/gid_map | paste -d: - -
#   sudo mkdir -p /srv/stroller
#   sudo chown UID:GID /srv/stroller
RUN groupadd --gid 10001 stroller && \
    useradd --uid 10001 --gid stroller --no-create-home --shell /usr/sbin/nologin stroller && \
    mkdir /data && chown stroller:stroller /data
COPY --from=builder /build/stroller /stroller
ENV RECORDINGS_DIR=/data
USER stroller
EXPOSE 8080
ENTRYPOINT ["/stroller"]
