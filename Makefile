AGENT ?= codex
BASE_URL ?= http://localhost:8080
SMOKE_HEALTH_PATH ?= /healthz
SMOKE_SLA_MS ?= 500
ENV_A ?= http://localhost:8080
ENV_B ?= http://localhost:8081

UNIT_PKG ?= ./internal/...
INTEGRATION_PKG ?= ./test/integration/...
E2E_PKG ?= ./test/e2e/...
SMOKE_PKG ?= ./test/smoke/...
DIFF_RUNNER ?= ./test/diff/main.go
DIFF_CASES ?= test/diff/cases.json
COMPOSE_FILE ?= test/docker-compose.test.yml

.PHONY: vet build test-unit test-unit-race test-cover test-integration test-e2e test-smoke test-ab test-gate test-gate-full looper-build

vet:
	go vet ./...

build:
	go build ./...

looper-build:
	go build -o looper .

test-unit:
	go test -count=1 $(UNIT_PKG)

test-unit-race:
	go test -race -count=1 $(UNIT_PKG)

test-cover:
	go test -coverprofile=coverage.out $(UNIT_PKG)
	go tool cover -func=coverage.out

test-integration:
	docker compose -f $(COMPOSE_FILE) up -d --wait
	go test -v -tags=integration $(INTEGRATION_PKG) ; \
	EXIT_CODE=$$?; \
	docker compose -f $(COMPOSE_FILE) down -v; \
	exit $$EXIT_CODE

test-e2e:
	BASE_URL=$(BASE_URL) go test -v -tags=e2e $(E2E_PKG)

test-smoke:
	BASE_URL=$(BASE_URL) SMOKE_HEALTH_PATH=$(SMOKE_HEALTH_PATH) SMOKE_SLA_MS=$(SMOKE_SLA_MS) go test -v -tags=smoke $(SMOKE_PKG)

test-ab:
	go run $(DIFF_RUNNER) -envA=$(ENV_A) -envB=$(ENV_B) -cases=$(DIFF_CASES)

# 快速门禁：开发自测 / looper verify 默认使用
test-gate: vet test-unit

# 交付全量门禁：发版或合并前执行
test-gate-full: vet build test-unit test-integration test-e2e test-smoke
