BINARY       := mt
INSTALL_NAME := mount
PKG       := .
PREFIX    ?= $(HOME)/.local
BIN_DIR   := $(PREFIX)/bin
APPS_DIR  := $(PREFIX)/share/applications

.PHONY: run build tidy test lint clean install uninstall

run:
	go run $(PKG)

build:
	go build -trimpath -ldflags="-s -w" -o $(BINARY) $(PKG)

tidy:
	go mod tidy

test:
	go test -race -cover ./...

lint:
	go vet ./...
	staticcheck ./...

clean:
	rm -f $(BINARY)

install: build
	@# Remove installs made under the old name (mt), here and from `go install`.
	rm -f $(APPS_DIR)/mt.desktop $(BIN_DIR)/$(BINARY) $(or $(GOBIN),$(HOME)/go/bin)/$(BINARY)
	install -Dm755 $(BINARY) $(BIN_DIR)/$(INSTALL_NAME)
	install -Dm644 mount.desktop $(APPS_DIR)/mount.desktop
	@command -v update-desktop-database >/dev/null && update-desktop-database $(APPS_DIR) || true

uninstall:
	rm -f $(BIN_DIR)/$(INSTALL_NAME) $(BIN_DIR)/$(BINARY) $(APPS_DIR)/mount.desktop $(APPS_DIR)/mt.desktop
	@command -v update-desktop-database >/dev/null && update-desktop-database $(APPS_DIR) || true
