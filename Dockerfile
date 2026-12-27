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

FROM alpine:3.24
RUN apk add --no-cache ca-certificates streamlink ffmpeg && \
    addgroup -g 10001 stroller && adduser -D -H -u 10001 -G stroller stroller && \
    mkdir /data && chown stroller:stroller /data
COPY --from=builder /build/stroller /usr/local/bin/stroller
USER stroller
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/stroller"]
