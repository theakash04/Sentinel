VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/sentinel-backup/sentinel/agent/internal/app.Version=$(VERSION) -X main.version=$(VERSION)
GOFLAGS := -trimpath
ARCHES := amd64 arm64 arm
# The GitHub repository that publishes the release: where its installers download from.
REPO ?= sentinel-backup/sentinel
export CGO_ENABLED := 0

.PHONY: all build release lambda images test test-go test-worker test-containers lint e2e sync-unit ui clean

all: build

build:
	go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o dist/sentinel ./agent/cmd/sentinel
	go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o dist/sentinel-watchdog ./watchdog/cmd/sentinel-watchdog

# Static binaries for every supported arch + SHA256SUMS (the install script
# expects sentinel_linux_<arch> assets next to SHA256SUMS on the release).
# GOARM=6 makes the 32-bit build run on every Raspberry Pi, including the Zero.
release:
	rm -rf dist && mkdir -p dist
	set -e; for arch in $(ARCHES); do \
	  GOOS=linux GOARCH=$$arch GOARM=6 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o dist/sentinel_linux_$$arch ./agent/cmd/sentinel; \
	  GOOS=linux GOARCH=$$arch GOARM=6 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o dist/sentinel-watchdog_linux_$$arch ./watchdog/cmd/sentinel-watchdog; \
	done
	$(MAKE) lambda
	for f in install.sh install-watchdog.sh; do \
	  sed 's|sentinel-backup/sentinel|$(REPO)|g' install/$$f > dist/$$f && chmod 755 dist/$$f || exit 1; \
	done
	sed -e 's|sentinel-backup/sentinel|$(REPO)|g' $(if $(filter v%,$(VERSION)),-e 's|SENTINEL_VERSION:-edge|SENTINEL_VERSION:-$(VERSION)|') \
	  install/docker-setup.sh > dist/docker-setup.sh && chmod 755 dist/docker-setup.sh
	cd dist && sha256sum sentinel_linux_* sentinel-watchdog_linux_* sentinel-watchdog_lambda.zip install.sh install-watchdog.sh docker-setup.sh > SHA256SUMS

# The watchdog as an AWS Lambda function (runtime provided.al2023); see deploy/lambda.
LAMBDA_ARCH ?= arm64
LAMBDA_ZIP ?= $(CURDIR)/dist/sentinel-watchdog_lambda.zip
lambda:
	mkdir -p dist/lambda
	GOOS=linux GOARCH=$(LAMBDA_ARCH) go build $(GOFLAGS) -tags lambda.norpc -ldflags '$(LDFLAGS)' -o dist/lambda/bootstrap ./watchdog/cmd/sentinel-watchdog
	cd dist/lambda && zip -q -X $(LAMBDA_ZIP) bootstrap

# Container images for this machine; the Dockerfile says how to build for others.
images:
	docker build --build-arg VERSION=$(VERSION) --target agent -t sentinel .
	docker build --build-arg VERSION=$(VERSION) --target watchdog -t sentinel-watchdog .

test: test-go test-worker

test-go:
	go vet ./...
	go test ./...

# Installs the Worker's dependencies when the lock file changed.
WORKER_DEPS := watchdog/worker/node_modules/.package-lock.json
$(WORKER_DEPS): watchdog/worker/package-lock.json
	cd watchdog/worker && npm ci --no-audit --no-fund
	touch $@

# TEST_REDIS=host:port of a throwaway Redis adds the Vercel tests.
test-worker: $(WORKER_DEPS)
	cd watchdog/worker && npm test && npm run typecheck

test-containers:
	scripts/container-test.sh

lint:
	test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)
	shellcheck install/*.sh scripts/*.sh deploy/*.sh deploy/lambda/*.sh

# Needs restic + rclone (and a built sentinel/sentinel-watchdog) in E2E_BIN.
E2E_BIN ?= dist
e2e: build
	scripts/e2e.sh $(E2E_BIN)

# Regenerate the Worker's copy of the dashboard after editing watchdog/ui/index.html.
ui:
	go run ./watchdog/ui/gen watchdog/worker/src/ui_html.ts

sync-unit:
	cp install/systemd/sentinel.service agent/cmd/sentinel/sentinel.service
	cp install/systemd/sentinel-watchdog.service watchdog/cmd/sentinel-watchdog/sentinel-watchdog.service

clean:
	rm -rf dist
