.PHONY: vet test test-integration test-fuzz build

vet:
	go vet ./...

test:
	go test -v -count=1 ./pkg/...

test-integration:
	go test -v -tags=integration ./pkg/...

test-fuzz:
	go test -fuzz=. -fuzztime=10s ./pkg/...

build:
	go build -o looper ./cmd/looper
