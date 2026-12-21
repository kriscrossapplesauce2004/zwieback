VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
export CGO_ENABLED := 0

.PHONY: all test clean publish dist/VERSION
all: dist/zwieback-x86_64 dist/zwieback-aarch64 dist/SHA256SUMS dist/VERSION

SRC := $(shell find . -name '*.go') go.mod go.sum internal/gpu/malishim/libEGL.so.1

dist/zwieback-x86_64: $(SRC)
	GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o $@ ./cmd/zwieback

dist/zwieback-aarch64: $(SRC)
	GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o $@ ./cmd/zwieback

dist/SHA256SUMS: dist/zwieback-x86_64 dist/zwieback-aarch64
	cd dist && sha256sum zwieback-x86_64 zwieback-aarch64 > SHA256SUMS

dist/VERSION:
	@mkdir -p dist
	echo $(VERSION) > $@

publish: all
	./scripts/publish.sh

test:
	go vet ./...
	go test ./...

clean:
	rm -rf dist
