# Use a project-local Go installation when available.
ifneq ($(wildcard $(CURDIR)/.local/go/bin/go),)
GO ?= $(CURDIR)/.local/go/bin/go
else
GO ?= go
endif

.PHONY: build test demo linux docs-check

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o spot-ci ./cmd/spot-ci

test:
	$(GO) vet ./...
	$(GO) test -race ./...

docs-check:
	$(GO) test -count=1 ./docs

demo:
	$(GO) run ./cmd/spot-ci demo

linux:
	@mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags="-s -w" -o dist/spot-ci-linux-amd64 ./cmd/spot-ci
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags="-s -w" -o dist/spot-ci-linux-arm64 ./cmd/spot-ci
	cd dist && shasum -a 256 spot-ci-linux-amd64 spot-ci-linux-arm64 > SHA256SUMS

.PHONY: package
package: docs-check linux
	@set -eu; for arch in amd64 arm64; do \
	  target="dist/spot-ci-linux-$$arch"; \
	  staging=$$(mktemp -d); \
	  cp "$$target" "$$staging/spot-ci"; \
	  trap 'rm -rf "$$staging"' EXIT; \
	  mkdir -p "$$staging/docs" "$$staging/assets" "$$staging/deploy" "$$staging/examples" "$$staging/guest"; \
	  sed '/^## 开发$$/,$$d' README.md > "$$staging/README.md"; \
	  cp docs/quickstart.md docs/configuration.md docs/deployment.md docs/operations.md \
	    docs/troubleshooting.md docs/security.md docs/architecture.md "$$staging/docs/"; \
	  cp config.example.yaml "$$staging/"; \
	  cp assets/icon.svg "$$staging/assets/"; \
	  cp deploy/controller.env.example deploy/spot-ci.service deploy/spot-ci-sweep.service deploy/spot-ci-sweep.timer "$$staging/deploy/"; \
	  cp examples/aliyun.yaml examples/multi-repo.yaml examples/workflow.yaml "$$staging/examples/"; \
	  cp guest/README.md guest/control guest/run guest/job-started guest/install.sh \
	    guest/spot-ci-runner.conf guest/spot-ci-runner@.service guest/spot-ci-runner-trusted.conf "$$staging/guest/"; \
	  for backend in cvm ecs gh; do \
	    mkdir -p "$$staging/internal/$$backend"; \
	    cp "internal/$$backend/README.md" "$$staging/internal/$$backend/"; \
	  done; \
	  $(GO) test -count=1 ./docs -args -docs-root "$$(cd "$$staging" && pwd)"; \
	  COPYFILE_DISABLE=1 tar -czf "$$target.tar.gz" -C "$$staging" .; \
	  rm -rf "$$staging"; \
	  trap - EXIT; \
	done
	cd dist && shasum -a 256 spot-ci-linux-amd64.tar.gz spot-ci-linux-arm64.tar.gz >> SHA256SUMS
