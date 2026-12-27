.PHONY: dev tun build test test-race test-integration test-web
dev:
	@set -ae; . ./.env.dev; set +a; go run ./cmd/stroller

tun:
	@set -a && . ./.env.dev && set +a && exec frpc -c frpc.toml

build:
	go build -trimpath -o stroller ./cmd/stroller

test:
	go test ./...

test-race:
	go test -race -count=5 ./...

test-integration:
	go test -tags integration -count=1 -run '^TestHLS$$' ./internal/recorder

test-web:
	node --test internal/web/app.test.mjs
