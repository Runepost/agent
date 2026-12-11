VERSION ?= dev
LDFLAGS  = -s -w -X main.version=$(VERSION)
ARCHES   = amd64 arm64
OSES     = linux darwin

.PHONY: build test vet check dist verify next-version

# Static binary for this machine, as the release workflow builds it.
build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/runepost ./cmd/runepost

test:
	go test -race ./...

vet:
	go vet ./...

# What CI runs before releasing.
check: vet test

# The release assets: dist/runepost-{linux,darwin}-{amd64,arm64} and dist/checksums.txt.
# The container image downloads the linux names. Outputs are overwritten in place.
dist:
	mkdir -p dist
	for os in $(OSES); do for arch in $(ARCHES); do \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags="$(LDFLAGS)" \
	    -o dist/runepost-$$os-$$arch ./cmd/runepost || exit 1; \
	done; done
	chmod +x dist/runepost-*
	cd dist && (sha256sum runepost-* 2>/dev/null || shasum -a 256 runepost-*) > checksums.txt

# Fail unless every asset is an executable (static for linux); run it too when it matches this machine.
verify:
	@for os in $(OSES); do for arch in $(ARCHES); do \
	  f=dist/runepost-$$os-$$arch; \
	  test -x $$f || { echo "$$f missing or not executable"; exit 1; }; \
	  if [ $$os = linux ]; then \
	    file $$f | grep -q 'statically linked' || { echo "$$f is not static"; exit 1; }; \
	  fi; \
	  echo "ok $$f"; \
	done; done
	@if [ "$$(uname -s)-$$(uname -m)" = "Linux-x86_64" ]; then ./dist/runepost-linux-amd64 version; fi

# The version the Release workflow would publish for the current HEAD (empty: none).
next-version:
	@scripts/next-version.sh
