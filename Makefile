# Build, test and package Rewind.
#   make build     the binaries, in bin/
#   make test      vet and the short test suite
#   make dist      release tarballs and SHA256SUMS for linux and darwin, in dist/
#   make docker    the image, as rewind:$(VERSION)
#   make demo      the vault and an agent container (docker compose)

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKG      = github.com/Vasant18/rewind/internal/buildinfo
LDFLAGS  = -s -w -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT) -X $(PKG).Date=$(DATE)
CMDS     = ./cmd/rewind ./cmd/rewindd ./cmd/rewind-demo ./cmd/rewind-rogue ./cmd/rewind-bench
PLATFORMS = linux/amd64 linux/arm64 darwin/amd64 darwin/arm64

# Archives name root as the owner, not the account that built them.
TAR_OWNER := $(shell tar --version 2>/dev/null | grep -q GNU && echo --owner=root:0 --group=root:0 || echo --uid 0 --gid 0 --uname root --gname root --no-xattrs --no-mac-metadata)

.PHONY: build vet test dist docker demo clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/ $(CMDS)

vet:
	go vet ./...

test: vet
	go test -short ./...

dist:
	rm -rf dist && mkdir -p dist
	@for p in $(PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; name=rewind-$(VERSION)-$$os-$$arch; \
	  mkdir -p dist/$$name; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$$name/ $(CMDS) || exit 1; \
	  cp LICENSE README.md dist/$$name/; cp -r examples dist/$$name/; \
	  COPYFILE_DISABLE=1 tar $(TAR_OWNER) -C dist -czf dist/$$name.tar.gz $$name; rm -rf dist/$$name; \
	done
	cd dist && shasum -a 256 *.tar.gz > SHA256SUMS
	@ls -l dist

docker:
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t rewind:$(VERSION) -t rewind:latest .

demo:
	docker compose up -d --build

clean:
	rm -rf bin dist
