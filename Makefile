BINARY_NAME := looper
CMD_PKG     := ./cmd/looper

ifeq ($(OS),Windows_NT)
RACE_FLAGS := -ldflags="-extldflags=-Wl,--disable-high-entropy-va,--disable-dynamicbase"
endif

.PHONY: build test test-race fuzz vet cross-build verify-all clean

build:
	go build -o bin/$(BINARY_NAME) $(CMD_PKG)

test:
	go test -count=1 ./...

# 竞态检测全量单测
test-race:
	go test -race $(RACE_FLAGS) -count=1 -v ./...

# 核心离散数学不变量与解析器 Fuzz 冒烟（按包存在情况自动触发）
fuzz:
	@if go test -list '^Fuzz' ./pkg/gate/... 2>/dev/null | grep -q '^Fuzz'; then \
		go test -fuzz=FuzzNormalize -fuzztime=5s ./pkg/gate/...; \
	fi
	@if go test -list '^Fuzz' ./pkg/dag/... 2>/dev/null | grep -q '^Fuzz'; then \
		go test -fuzz=FuzzDAG -fuzztime=5s ./pkg/dag/...; \
	fi

vet:
	go vet ./...

# 双平台交叉编译验证（校验 proc_windows.go 与 proc_unix.go 无编译回归）
cross-build:
	GOOS=windows GOARCH=amd64 go build -o bin/$(BINARY_NAME)-windows-amd64.exe $(CMD_PKG)
	GOOS=linux   GOARCH=amd64 go build -o bin/$(BINARY_NAME)-linux-amd64 $(CMD_PKG)

# 阶段结束一键总验收
verify-all: vet test-race fuzz cross-build
	@echo "=== ALL VERIFICATION GATES PASSED ==="

clean:
	rm -rf bin/