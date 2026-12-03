PLUGIN_ID := auto-limit-reset
VERSION ?= 0.0.0-dev
GOOS ?= $(shell go env GOOS)
GOARCH ?= $(shell go env GOARCH)

EXT_linux := so
EXT_darwin := dylib
EXT_windows := dll
EXT := $(or $(EXT_$(GOOS)),so)
LIB := dist/$(PLUGIN_ID).$(EXT)

.PHONY: build test vet clean

build:
	mkdir -p dist
	CGO_ENABLED=1 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -buildmode=c-shared \
		-ldflags "-s -w -X main.pluginVersion=$(VERSION)" -o $(LIB) .
	rm -f dist/$(PLUGIN_ID).h

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -rf dist
