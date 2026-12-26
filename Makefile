VERSION ?= 0.1.0
GO ?= go
MODE ?= dual
BIN_DIR := bin

ifeq ($(MODE),v2)
GO_TAGS := -tags cpa_v2_only
else ifeq ($(MODE),dual)
GO_TAGS :=
else
$(error MODE must be dual or v2)
endif

UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
PLUGIN_EXT := dylib
else
PLUGIN_EXT := so
endif

TARGET := $(BIN_DIR)/codex-warmup-v$(VERSION).$(PLUGIN_EXT)
SOURCES := $(wildcard *.go) go.mod go.sum

.PHONY: build test check clean

build: $(TARGET)

$(TARGET): $(SOURCES)
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=1 $(GO) build $(GO_TAGS) -buildmode=c-shared -trimpath -o $(TARGET) .
	@rm -f $(BIN_DIR)/codex-warmup-v$(VERSION).h

test:
	$(GO) test ./...

check:
	$(GO) vet ./...
	$(GO) test -race ./...

clean:
	rm -rf $(BIN_DIR)
