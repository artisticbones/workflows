.PHONY: vet test test-unit test-mock test-smoke test-e2e test-all test-integration test-fuzz build

vet:
	go vet ./...

test: test-unit

test-unit:
	go test -v -count=1 ./pkg/...

test-mock:
	go test -v -tags=mock -count=1 ./pkg/...

test-smoke:
	go test -v -tags=smoke -count=1 ./cmd/...

test-e2e:
	go test -v -tags=e2e -count=1 ./cmd/...

test-all: vet test-unit test-mock test-smoke test-e2e

test-integration:
	go test -v -tags=integration ./pkg/...

test-fuzz:
	go test -fuzz=. -fuzztime=10s ./pkg/...

build:
	go build -o looper ./cmd/looper
