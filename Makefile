.PHONY: build test lint vet staticcheck vulncheck shellcheck check-secrets lint-tools hooks release-check dist labels run docker clean

# CI runs `make lint test`, the same two targets you run locally.

GO ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build:
	$(GO) build -ldflags "-X main.version=$(VERSION)" -o bin/tspages ./cmd/tspages

## test: unit and integration tests with the race detector, never cached.
test:
	$(GO) test -race -count=1 ./...

## lint: gofmt, go vet, staticcheck, govulncheck, shellcheck, check-secrets.
lint: vet staticcheck vulncheck shellcheck check-secrets
	@out=$$(gofmt -l $$(git ls-files -co --exclude-standard '*.go')); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vet:
	$(GO) vet ./...

## lint-tools: staticcheck and govulncheck at the versions tools/go.mod pins.
lint-tools:
	$(GO) build -C tools -o $(CURDIR)/bin/lint/ honnef.co/go/tools/cmd/staticcheck golang.org/x/vuln/cmd/govulncheck

staticcheck: lint-tools
	bin/lint/staticcheck ./...

vulncheck: lint-tools
	bin/lint/govulncheck ./...

## shellcheck: required in CI (ubuntu runners ship it); skipped with a warning locally if missing.
shellcheck:
	@if command -v shellcheck >/dev/null; then shellcheck scripts/*.sh scripts/pre-commit; \
	elif [ -n "$$CI" ]; then echo "shellcheck not installed"; exit 1; \
	else echo "shellcheck not installed; skipping (brew install shellcheck)"; fi

check-secrets:
	@sh scripts/check-secrets.sh

## hooks: install the secret-blocking pre-commit hook.
hooks:
	cp scripts/pre-commit "$$(git rev-parse --git-path hooks)/pre-commit"
	chmod +x "$$(git rev-parse --git-path hooks)/pre-commit"
	@echo "installed pre-commit hook"

## release-check: is HEAD ready to tag as TAG? make release-check TAG=v0.2.0
release-check:
	@sh scripts/release-check.sh "$(TAG)"

## dist: release tarballs in dist/, as release.yml builds them. make dist VERSION=v0.2.0
dist:
	sh scripts/dist.sh "$(VERSION)"

## labels: create or update the repo's GitHub labels (needs gh, repo write access).
labels:
	sh scripts/labels.sh

run: build
	./bin/tspages serve -data ./data

docker:
	docker build -t tspages:latest .

clean:
	rm -rf bin dist
