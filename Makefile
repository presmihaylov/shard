BIN      := bin/shard
SHARD_INIT_BIN := bin/shard-init
VZ_SHIM_BIN := pkg/vzshim/shim/shard-vz-shim
VZ_INIT_BIN := pkg/vzshim/shim/shard-init
PKG      := github.com/presmihaylov/shard
# Only a v tag names a release; the kernel tags share the repo, so any other build names its commit.
VERSION  ?= $(or $(shell git describe --tags --match 'v[0-9]*' --dirty 2>/dev/null),$(addprefix dev-,$(shell git describe --always --dirty --exclude '*' 2>/dev/null)),dev)
# RELEASE=1 drops the symbol table, DWARF and the build paths; a panic still prints its stack.
STRIP    := $(if $(RELEASE),-s -w)
TRIM     := $(if $(RELEASE),-trimpath)
LDFLAGS  := -X main.version=$(VERSION) $(STRIP)

GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.11.0

# The SSH name of your own Linux test box. Only the devbox targets and itest need it.
DEVBOX ?= $(error set DEVBOX to the SSH name of your Linux test box, for example DEVBOX=my-box)
# Where the binaries land on the box.
DEVBOX_PREFIX ?= /usr/local/bin
# PROVIDER is the substrate the e2e daemon runs on: gvisor or sysbox.
PROVIDER ?= gvisor

# Without them the Tailscale device serves its tailnet debug pages of the daemon and the nameserver of the host, so every build and test has them.
TAGS := ts_omit_debug,ts_omit_peerapiserver
export GOFLAGS += -tags=$(TAGS)

# Which packages `make itest` runs on the box. Narrow it while you work on one ticket.
ITEST_PKG ?= ./services/network/... ./services/provider/gvisor/... ./services/provider/sysbox/... ./services/provider/runc/...

include packaging/kernel/version.mk
# The guest kernel arch to build: arm64 or amd64.
ARCH ?= arm64
# The Linux arch build-linux and build-shard-init-linux target; the release builds amd64 and arm64.
LINUX_ARCH ?= amd64
# The Mac arch the darwin build targets; the release builds both on one arm64 Mac, one after the other.
DARWIN_ARCH ?= $(shell go env GOARCH)
KERNEL_OUT := bin/kernel
KERNEL_IMAGE := packaging-kernel-builder

.PHONY: all build build-linux build-shard-init build-shard-init-linux build-shard-vz-shim build-shard-vz-init build-darwin test test-integration e2e-test vet lint lint-fix fmt fmt-check vuln check clean devbox-sync devbox-test itest e2e devbox-e2e e2e-firecracker devbox-demo kernel kernel-reproducible openapi cli-docs sdk-ts sdk-ts-check sdk-py sdk-py-check sdk-gate sdk-release-test

all: check build

build:
	go build $(TRIM) -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/shard

# Static, so a Linux runner's default cgo never ties the release binary to that runner's glibc.
build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(LINUX_ARCH) go build $(TRIM) -ldflags "$(LDFLAGS)" -o $(BIN)-linux-$(LINUX_ARCH) ./cmd/shard

# The supervisor is PID 1 in the guest, so it is static: the image may be musl or have no libc.
build-shard-init:
	CGO_ENABLED=0 go build $(TRIM) -ldflags "$(STRIP)" -o $(SHARD_INIT_BIN) ./cmd/shard-init

# The guest arch must match the box that runs the sandbox, so this one ships beside shard.
build-shard-init-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(LINUX_ARCH) go build $(TRIM) -ldflags "$(STRIP)" -o $(SHARD_INIT_BIN)-linux-$(LINUX_ARCH) ./cmd/shard-init

# The shim holds one Virtualization.framework VM. It lands where pkg/vzshim embeds it, signed, so a direct run works too.
build-shard-vz-shim:
	CGO_ENABLED=1 GOOS=darwin GOARCH=$(DARWIN_ARCH) go build $(TRIM) -ldflags "$(STRIP)" -o $(VZ_SHIM_BIN) ./cmd/shard-vz-shim
	codesign --sign - --force --entitlements pkg/vzshim/shim/entitlements.plist $(VZ_SHIM_BIN)

# A VM boots the host's arch, so the guest init is linux on this Mac's arch, and it lands where pkg/vzshim embeds it.
build-shard-vz-init:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(DARWIN_ARCH) go build $(TRIM) -ldflags "$(STRIP)" -o $(VZ_INIT_BIN) ./cmd/shard-init

# The Mac build: cgo over the framework never cross-compiles, and the daemon carries the shim and the guest init it will install.
build-darwin: build-shard-vz-shim build-shard-vz-init
	CGO_ENABLED=1 GOOS=darwin GOARCH=$(DARWIN_ARCH) go build $(TRIM) -ldflags "$(LDFLAGS)" -o $(BIN)-darwin-$(DARWIN_ARCH) ./cmd/shard

test:
	go test ./...

# Needs runsc, netns or KVM, so it only runs on the Linux box, as root.
# -p 1 because these tests own host state: the bridge, the nft table and /var/run/netns.
test-integration:
	go test -tags integration,$(TAGS) -p 1 ./...

# The hardened sshd runs no sftp subsystem, so scp needs -O.
devbox-sync: build-linux build-shard-init-linux
	scp -O -q $(BIN)-linux-$(LINUX_ARCH) $(SHARD_INIT_BIN)-linux-$(LINUX_ARCH) $(DEVBOX):/tmp/
	ssh $(DEVBOX) 'sudo install -m0755 /tmp/shard-linux-$(LINUX_ARCH) $(DEVBOX_PREFIX)/shard && \
		sudo install -m0755 /tmp/shard-init-linux-$(LINUX_ARCH) $(DEVBOX_PREFIX)/shard-init'
	@installed=$$(ssh $(DEVBOX) $(DEVBOX_PREFIX)/shard version 2>/dev/null | sed -n 's/^client //p'); \
		if [ "$$installed" != "$(VERSION)" ]; then \
			echo "the devbox runs $$installed, not $(VERSION): the install did not land"; \
			exit 1; \
		fi; \
		echo "the devbox runs $$installed"

# Runs integration tests on the box, as root, over the binaries devbox-sync just installed.
# .claude holds a worktree per in-flight ticket, which is a second checkout and never the one under test.
itest: devbox-sync
	tar czf - --exclude bin --exclude .git --exclude .claude . | ssh $(DEVBOX) 'rm -rf ~/shard && mkdir -p ~/shard && tar xzf - -C ~/shard && cd ~/shard && sudo $$(command -v go || echo /usr/local/go/bin/go) test -tags integration,$(TAGS) -count=1 -p 1 -v $(ITEST_PKG)'

# The whole suite, which is the same target with no package filter. gVisor only: a cloud box usually has no KVM.
devbox-test: ITEST_PKG = ./...
devbox-test: itest

# SHARD-17: the whole lifecycle on this host, the way a stranger with a fresh box would drive it, over a daemon it starts.
e2e:
	PROVIDER=$(PROVIDER) ./scripts/e2e.sh

# The guards in that script decide what gets deleted, so they are tested off the box, without root.
e2e-test:
	./scripts/e2e_test.sh

# SHARD-268: the same lifecycle on Firecracker, on this host. On demand only: it needs /dev/kvm on bare metal, which
# CI and the devbox do not have, so nothing else here calls it. Rent a KVM box, run it as root, destroy the box.
e2e-firecracker:
	./scripts/e2e-fc.sh

# The same script on the box, over a fresh copy of this tree.
devbox-e2e:
	tar czf - --exclude bin --exclude .git --exclude .claude . | ssh $(DEVBOX) 'sudo rm -rf ~/shard-e2e && mkdir -p ~/shard-e2e && tar xzf - -C ~/shard-e2e && cd ~/shard-e2e && sudo PROVIDER=$(PROVIDER) PATH=$$PATH:/usr/local/go/bin ./scripts/e2e.sh'

# Records the SHARD-36 demo on the box, over the binaries devbox-sync just installed, into docs/demo.cast.
devbox-demo: devbox-sync
	tar czf - --exclude bin --exclude .git --exclude .claude . | ssh $(DEVBOX) 'sudo rm -rf ~/shard-demo && mkdir -p ~/shard-demo && tar xzf - -C ~/shard-demo && cd ~/shard-demo && sudo asciinema rec --overwrite --cols 120 --rows 40 -c ./scripts/demo.sh demo.cast'
	ssh $(DEVBOX) 'cat ~/shard-demo/demo.cast' > docs/demo.cast

vet:
	go vet ./...

# Needs golangci-lint v2: brew install golangci-lint
lint:
	golangci-lint run ./...

lint-fix:
	golangci-lint run --fix ./...

fmt:
	golangci-lint fmt

fmt-check:
	golangci-lint fmt --diff

vuln:
	scripts/vuln.sh $(GOVULNCHECK)

# Regenerates the spec and the REST API reference pages from the routes; a unit test fails while either differs (SHARD-489, SHARD-714).
openapi:
	go run ./cmd/shard-openapi docs/openapi.json
	go run ./cmd/shard-apidocs website/src/content/docs/docs/reference/api

# Regenerates the CLI reference pages of the site from cli/help.go; a unit test fails while they differ.
cli-docs:
	go run ./cmd/shard-clidocs website/src/content/docs/docs/reference/cli

# Regenerates the TypeScript SDK's private types from docs/openapi.json; sdk-ts-check fails while they differ.
sdk-ts:
	cd sdks/typescript && npm run generate

# The TypeScript SDK's gates, as CI runs them; needs Node 22.
sdk-ts-check:
	cd sdks/typescript && npm ci --no-audit --no-fund && npm run generate
	git diff --exit-code -- sdks/typescript/src/generated || { echo "the generated types drifted from docs/openapi.json: run make sdk-ts"; exit 1; }
	cd sdks/typescript && npm run typecheck && npm test && npm run build

check: fmt-check vet lint test e2e-test

# The Python SDK's generated code: the private client from docs/openapi.json, then the sync twins of the async source.
sdk-py:
	cd sdks/python && rm -rf src/useshards/_generated && \
		uv run --locked openapi-python-client generate --path ../../docs/openapi.json --config openapi-python-client.yml \
			--custom-template-path templates --meta none --output-path src/useshards/_generated --fail-on-warning && \
		uv run --locked python scripts/unasync.py

# The Python SDK's gate. Its shared suite needs a daemon, so only the unit tests run here.
sdk-py-check:
	cd sdks/python && uv run --locked ruff check src scripts suite tests examples && \
		uv run --locked ruff format --check src scripts suite tests examples && \
		uv run --locked mypy && \
		uv run --locked python scripts/unasync.py --check && \
		uv run --locked pytest -q tests

# The SDK release gate: both packages built and installed, both suites and the cross-SDK checks, against the daemon at SHARD_REMOTE.
sdk-gate:
	uv run --no-project --python '>=3.11' python sdks/gate/gate.py $(SDK_GATE_FLAGS)

# The release tooling's own tests: the version bridge, the changeset check, the publish plan and the artifact compare.
sdk-release-test:
	uv run --no-project --python '>=3.11' python -m unittest discover -s sdks/release -p '*_test.py'

clean:
	rm -rf bin $(VZ_SHIM_BIN) $(VZ_INIT_BIN)

# One guest kernel, built in the pinned amd64 image so the bytes match CI wherever it runs (SHARD-232).
kernel:
	docker build --platform linux/amd64 -q -t $(KERNEL_IMAGE) packaging/kernel >/dev/null
	mkdir -p $(KERNEL_OUT)/$(ARCH) $(KERNEL_OUT)/cache
	docker run --rm --platform linux/amd64 \
		-e KERNEL_VERSION=$(KERNEL_VERSION) -e KERNEL_SHA256=$(KERNEL_SHA256) \
		-v $(CURDIR)/packaging/kernel:/config:ro \
		-v $(CURDIR)/$(KERNEL_OUT)/cache:/cache \
		-v $(CURDIR)/$(KERNEL_OUT)/$(ARCH):/out \
		$(KERNEL_IMAGE) $(ARCH)

# Builds twice and refuses a hash that moved; the release workflow runs this before it publishes.
kernel-reproducible:
	$(MAKE) kernel ARCH=$(ARCH)
	cp $(KERNEL_OUT)/$(ARCH)/*.sha256 $(KERNEL_OUT)/$(ARCH).first.sha256
	$(MAKE) kernel ARCH=$(ARCH)
	diff $(KERNEL_OUT)/$(ARCH).first.sha256 $(KERNEL_OUT)/$(ARCH)/*.sha256
