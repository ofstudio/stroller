.PHONY: dev build test test-race test-integration
dev:
	@set -ae; . ./.env.dev; set +a; go run ./cmd/stroller

build:
	go build -trimpath -o stroller ./cmd/stroller

test:
	go test ./...

test-race:
	go test -race -count=5 ./...

test-integration:
	go test -tags integration -count=1 -run '^TestHLS$$' ./internal/recorder
