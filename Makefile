GOARCH ?= $(strip $(shell go env GOARCH))
GOAMD64 ?= v1
GOARM64 ?= v8.0
ifeq ($(GOARCH),amd64)
GO_PLUGIN_CGO_CFLAGS ?= -march=x86-64
else ifeq ($(GOARCH),arm64)
GO_PLUGIN_CGO_CFLAGS ?= -march=armv8-a
endif
ifeq ($(OS),Windows_NT)
PLUGIN_EXT := dll
else ifeq ($(shell uname -s),Darwin)
PLUGIN_EXT := dylib
else
PLUGIN_EXT := so
endif

auto-mode-review.$(PLUGIN_EXT): $(wildcard *.go) go.mod go.sum
	GOARCH=$(GOARCH) GOAMD64=$(GOAMD64) GOARM64=$(GOARM64) CGO_CFLAGS="$(strip $(GO_PLUGIN_CGO_CFLAGS) $(CGO_CFLAGS))" go build -buildmode=c-shared -o $@ .
	rm -f auto-mode-review.h
