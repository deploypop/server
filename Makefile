.PHONY: build check test integration run migrate dev
build:
	go build -trimpath -o bin/ ./cmd/...
check:
	test -z "$$(gofmt -l cmd internal)"
	go mod verify
	go vet ./...
	$(MAKE) test build
test:
	go test -race ./...
integration: build
	bash scripts/cluster.sh integration
dev: build
	bash scripts/cluster.sh dev
run:
	go run ./cmd/api
migrate:
	go run ./cmd/migrate
