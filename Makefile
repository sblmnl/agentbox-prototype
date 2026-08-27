GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
PREFIX  ?= /usr/local

# The development rig (.agentbox/README.md): a base image carrying a container
# engine and a Kata runtime, so a box built on it can create nested boxes.
DEV_IMAGE    ?= agentbox-devbase:1
KATA_VERSION ?= 4.1.0

.PHONY: all build test test-privileged fmt-check vet man-lint clean install \
        dev-image dev-image-digests

all: fmt-check vet build test

build:
	CGO_ENABLED=0 $(GO) build -trimpath ./cmd/agentbox

test:
	$(GO) test ./...

# The Layer-0 real-mount test needs root/CAP_SYS_ADMIN; it skips
# visibly elsewhere. CI for the container tier runs this target as root.
test-privileged:
	$(GO) test -run TestLayer0RealMounts ./internal/mask/ -v
	$(GO) test -run TestFilterRealMount ./internal/share/ -v

fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vet:
	$(GO) vet ./...

# Requires mandoc or groff.
man-lint:
	@for m in docs/man/agentbox.1 docs/man/agentbox.toml.5 docs/man/agentbox-security.7; do \
		if command -v mandoc >/dev/null; then mandoc -T lint -W warning $$m || exit 1; \
		elif command -v groff >/dev/null; then groff -man -t -z -ww $$m || exit 1; \
		else echo "skipping $$m (no mandoc/groff)"; fi; \
	done

# Build the dev rig's base image -- this repository's default box is built on
# it, so this is a prerequisite for `agentbox up` here, not an optional extra.
# agentbox.toml references it by tag, and a tag does not change when the image
# contents do: a rebuild needs `agentbox --rebuild --recreate` to take effect
# on an existing box.
dev-image:
	docker build -t $(DEV_IMAGE) -f agentbox.dockerfile \
	  --build-arg AGENTBOX_UID=$(shell id -u) \
	  --build-arg AGENTBOX_GID=$(shell id -g) \
	  --build-arg AGENTBOX_GUEST_ROOT=allow .

# Print the pinned digests for a Kata release, to paste into agentbox.dockerfile.
# GitHub publishes a sha256 for every release asset, which is the authority
# here: upstream ships no checksum file of its own.
dev-image-digests:
	@command -v jq >/dev/null || { echo "jq is required"; exit 1; }
	@curl -fsSL "https://api.github.com/repos/kata-containers/kata-containers/releases/tags/$(KATA_VERSION)" \
	  | jq -r '.assets[] | select(.name | test("^kata-static-.*-(amd64|arm64)\\.tar\\.zst$$")) | "ARG KATA_SHA256_" + (if (.name | test("amd64")) then "AMD64" else "ARM64" end) + "=" + (.digest | ltrimstr("sha256:"))'

install: build
	install -Dm755 agentbox $(DESTDIR)$(PREFIX)/bin/agentbox
	install -Dm644 docs/man/agentbox.1 $(DESTDIR)$(PREFIX)/share/man/man1/agentbox.1
	install -Dm644 docs/man/agentbox.toml.5 $(DESTDIR)$(PREFIX)/share/man/man5/agentbox.toml.5
	install -Dm644 docs/man/agentbox-security.7 $(DESTDIR)$(PREFIX)/share/man/man7/agentbox-security.7

clean:
	rm -rf agentbox dist
