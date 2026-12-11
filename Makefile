.PHONY: build test bench lint proto docker-up docker-down clean

BIN_DIR := bin

build:
	@mkdir -p $(BIN_DIR)
	go build -o $(BIN_DIR)/ggcache ./cmd/ggcache
	go build -o $(BIN_DIR)/ggcache-cli ./cmd/ggcache-cli
	go build -o $(BIN_DIR)/ggcache-bench ./cmd/ggcache-bench

test:
	go test -race -count=1 ./...

bench:
	go test -bench=. -benchmem -run='^$$' ./internal/eviction ./internal/storage

lint:
	go vet ./...
	golangci-lint run

proto:
	buf lint
	buf generate

docker-up:
	docker compose up -d --build

docker-down:
	docker compose down -v

clean:
	rm -rf $(BIN_DIR) coverage.out
