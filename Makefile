# ─────────────────────────────────────────────────────────────────────────────
# go-bmc-proxy-cache Makefile
#
# Common targets
#   make setup        — install tools, verify config files (run once)
#   make dev-start    — build + start proxy and mock BMC in the background
#   make dev-stop     — stop proxy and mock BMC
#   make dev-restart  — rebuild and hot-swap the proxy (leave mock BMC running)
#   make build        — compile proxy and mock-bmc binaries
#   make test         — run tests with the race detector
#   make lint         — run golangci-lint
#   make run          — build and run the proxy in the foreground
#   make clean        — remove build artefacts
# ─────────────────────────────────────────────────────────────────────────────

PROJECT_NAME := $(notdir $(CURDIR))
GIT_OWNER    := $(shell git remote get-url origin 2>/dev/null \
                  | sed -E 's|.*[:/]([^/]+)/[^/.]+.*|\1|' \
                  || echo "unknown")
GIT_SHA      := $(shell git rev-parse --short HEAD 2>/dev/null || echo "dev")
REPO         ?= ghcr.io/$(GIT_OWNER)/$(PROJECT_NAME)

BIN_DIR      := bin
PROXY_BIN    := $(BIN_DIR)/go-bmc-proxy-cache
MOCK_BIN     := $(BIN_DIR)/mock-bmc

# Dev process state
PROXY_PORT    := 8080
MOCK_BMC_PORT := 8443
PROXY_PID     := /tmp/.bmc-proxy.pid
MOCK_PID      := /tmp/.bmc-mock.pid
DEV_CREDS     := /tmp/.bmc-dev-credentials.yaml
PROXY_LOG     := /tmp/.bmc-proxy.log
MOCK_LOG      := /tmp/.bmc-mock.log

.DEFAULT_GOAL := all
.PHONY: all setup dev-start dev-stop dev-restart build build-linux run \
        test test-v test-cover test-integration lint \
        docker-build docker-push clean vendor

# ── Default ────────────────────────────────────────────────────────────────────
all: lint test build

# ── Setup (idempotent, run once) ───────────────────────────────────────────────
# Installs required Go tools and ensures config files exist.
# Safe to re-run — does nothing if everything is already in place.
setup:
	@echo "==> Setting up dev environment..."
	@# Install golangci-lint if missing
	@which golangci-lint >/dev/null 2>&1 \
		|| (echo "  Installing golangci-lint..." \
			&& go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest)
	@# Create credentials.yaml if it does not exist
	@if [ ! -f conf/credentials.yaml ]; then \
		printf 'credentials:\n  - host: "*.example.com"\n    username: admin\n    password: changeme\n' \
			> conf/credentials.yaml; \
		echo "  Created conf/credentials.yaml — update with your BMC host globs and credentials"; \
	else \
		echo "  conf/credentials.yaml already exists"; \
	fi
	@# Sync Go module dependencies
	@echo "  Running go mod tidy..."
	@go mod tidy
	@echo ""
	@echo "==> Setup complete."
	@echo "  Run 'make dev-start' to start the proxy and a local mock BMC."

# ── Dev start ─────────────────────────────────────────────────────────────────
# Builds both binaries, launches the mock BMC and the proxy in the background,
# then prints instructions for sending test requests.
dev-start: build
	@echo "==> Starting dev environment..."
	@# Write ephemeral credentials that match all hosts for the mock BMC.
	@printf 'credentials:\n  - host: "*"\n    username: devuser\n    password: devpass\n' \
		> $(DEV_CREDS)
	@# Start the mock BMC — redirect to log file so the make subprocess can exit
	@# while the background processes keep running.
	@$(MOCK_BIN) --port $(MOCK_BMC_PORT) >$(MOCK_LOG) 2>&1 & echo $$! > $(MOCK_PID)
	@sleep 0.3
	@echo "  Mock BMC started  (pid=$$(cat $(MOCK_PID)))  https://127.0.0.1:$(MOCK_BMC_PORT)"
	@# Start the proxy with the dev token and ephemeral credentials file.
	@AUTH_TOKENS=dev-token CREDENTIALS_FILE=$(DEV_CREDS) \
		./$(PROXY_BIN) >$(PROXY_LOG) 2>&1 & echo $$! > $(PROXY_PID)
	@echo "  Waiting for proxy on :$(PROXY_PORT)..."
	@for i in $$(seq 1 30); do \
		curl -sf http://127.0.0.1:$(PROXY_PORT)/metrics >/dev/null 2>&1 && break; \
		sleep 0.3; \
	done
	@curl -sf http://127.0.0.1:$(PROXY_PORT)/metrics >/dev/null 2>&1 \
		|| (echo "ERROR: proxy did not start — check the output above"; \
			kill $$(cat $(MOCK_PID) 2>/dev/null) 2>/dev/null; \
			rm -f $(PROXY_PID) $(MOCK_PID) $(DEV_CREDS); exit 1)
	@echo "  Proxy started     (pid=$$(cat $(PROXY_PID)))  http://127.0.0.1:$(PROXY_PORT)"
	@echo ""
	@echo "  Dev environment ready."
	@echo ""
	@echo "  Example requests:"
	@echo "    # List Systems (cache MISS on first call, HIT on second)"
	@echo "    curl -s -H 'Authorization: Bearer dev-token' \\"
	@echo "            -H 'X-BMC-Host: 127.0.0.1:$(MOCK_BMC_PORT)' \\"
	@echo "            http://127.0.0.1:$(PROXY_PORT)/redfish/v1/Systems | jq ."
	@echo ""
	@echo "    # Reset system (invalidates the Systems cache tree)"
	@echo "    curl -s -X POST \\"
	@echo "            -H 'Authorization: Bearer dev-token' \\"
	@echo "            -H 'X-BMC-Host: 127.0.0.1:$(MOCK_BMC_PORT)' \\"
	@echo "            -H 'Content-Type: application/json' \\"
	@echo "            -d '{\"ResetType\":\"GracefulShutdown\"}' \\"
	@echo "            http://127.0.0.1:$(PROXY_PORT)/redfish/v1/Systems/1/Actions/ComputerSystem.Reset | jq ."
	@echo ""
	@echo "    # Prometheus metrics"
	@echo "    curl -s http://127.0.0.1:$(PROXY_PORT)/metrics | grep bmcproxy"
	@echo ""
	@echo "  Logs: tail -f $(PROXY_LOG)   tail -f $(MOCK_LOG)"
	@echo "  Run 'make dev-stop' to stop."

# ── Dev stop ──────────────────────────────────────────────────────────────────
# Stops the background proxy and mock BMC processes.
dev-stop:
	@echo "==> Stopping dev environment..."
	@if [ -f $(PROXY_PID) ]; then \
		kill "$$(cat $(PROXY_PID))" 2>/dev/null \
			&& echo "  Proxy stopped" \
			|| echo "  Proxy was not running"; \
		rm -f $(PROXY_PID); \
	else \
		echo "  Proxy was not running"; \
	fi
	@if [ -f $(MOCK_PID) ]; then \
		kill "$$(cat $(MOCK_PID))" 2>/dev/null \
			&& echo "  Mock BMC stopped" \
			|| echo "  Mock BMC was not running"; \
		rm -f $(MOCK_PID); \
	else \
		echo "  Mock BMC was not running"; \
	fi
	@rm -f $(DEV_CREDS) $(PROXY_LOG) $(MOCK_LOG)
	@echo "==> Dev environment stopped."

# ── Dev restart ───────────────────────────────────────────────────────────────
# Rebuilds and hot-swaps the proxy without touching the mock BMC.
# Run this in a second terminal while the dev environment is already running.
dev-restart: build
	@echo "==> Restarting proxy..."
	@if [ -f $(PROXY_PID) ]; then \
		kill "$$(cat $(PROXY_PID))" 2>/dev/null || true; \
		rm -f $(PROXY_PID); \
	fi
	@AUTH_TOKENS=dev-token CREDENTIALS_FILE=$(DEV_CREDS) \
		./$(PROXY_BIN) >$(PROXY_LOG) 2>&1 & echo $$! > $(PROXY_PID)
	@for i in $$(seq 1 20); do \
		curl -sf http://127.0.0.1:$(PROXY_PORT)/metrics >/dev/null 2>&1 && break; \
		sleep 0.3; \
	done
	@curl -sf http://127.0.0.1:$(PROXY_PORT)/metrics >/dev/null 2>&1 \
		&& echo "  Proxy restarted (pid=$$(cat $(PROXY_PID)))" \
		|| echo "ERROR: proxy did not start — check $(PROXY_LOG)"

# ── Build ─────────────────────────────────────────────────────────────────────
build:
	@mkdir -p $(BIN_DIR)
	go build -ldflags="-X main.version=$(GIT_SHA)" -o $(PROXY_BIN) ./cmd/go-bmc-proxy-cache
	go build -ldflags="-X main.version=$(GIT_SHA)" -o $(MOCK_BIN)  ./cmd/mock-bmc

build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
		-ldflags="-s -w -X main.version=$(GIT_SHA)" \
		-o $(PROXY_BIN) ./cmd/go-bmc-proxy-cache

# ── Run ───────────────────────────────────────────────────────────────────────
run: build
	./$(PROXY_BIN)

# ── Test ──────────────────────────────────────────────────────────────────────
test:
	go test -race ./internal/...

test-v:
	go test -v -race ./internal/...

test-cover:
	@mkdir -p .coverage
	go test -race -coverprofile=.coverage/coverage.out ./internal/...
	go tool cover -html=.coverage/coverage.out -o .coverage/coverage.html
	@echo "  Coverage report: .coverage/coverage.html"

# test-integration: runs the Makefile lifecycle tests (setup, dev-start, dev-stop).
# Requires the build toolchain and starts/stops real processes on ports 8080 and 8443.
test-integration: build
	go test -v -count=1 -tags integration -timeout 120s ./test/...

# ── Lint ──────────────────────────────────────────────────────────────────────
lint:
	golangci-lint run ./...

# ── Docker ────────────────────────────────────────────────────────────────────
docker-build:
	docker build \
		--build-arg GIT_SHA=$(GIT_SHA) \
		-t $(PROJECT_NAME):$(GIT_SHA) \
		-t $(PROJECT_NAME):latest \
		.

docker-push: docker-build
	docker tag $(PROJECT_NAME):$(GIT_SHA) $(REPO):$(GIT_SHA)
	docker push $(REPO):$(GIT_SHA)

# ── Misc ──────────────────────────────────────────────────────────────────────
vendor:
	go mod vendor

clean:
	go clean
	rm -rf $(BIN_DIR)/ .coverage/
	rm -f $(PROXY_PID) $(MOCK_PID) $(DEV_CREDS) $(PROXY_LOG) $(MOCK_LOG)
