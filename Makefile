.PHONY: build test run docker clean

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build:
	go build -ldflags "-X main.version=$(VERSION)" -o bin/tspages ./cmd/tspages

test:
	go vet ./...
	go test ./...

run: build
	./bin/tspages serve -data ./data

docker:
	docker build -t tspages:latest .

clean:
	rm -rf bin
