# AGENTS.md

Instructions file for coding agents.

## Environment Setup

* Use the minimum Go version specified in go.mod
* Warn the user about an old Go version
* Use GNU Make to build the looper binary with `make build`. See Makefile.

## Commands

### Tests

```bash
go test -v ./...                               # run all tests with Go directly
go test -v ./pkg/...                           # run Looper package tests
go test -v ./pkg/<pkg>/...                     # run tests in specific package
go test -v -test.run TestName ./pkg/<pkg>/...  # run a specific test
```

Use dedicated make targets only when requested.

```bash
make test                                      # run ./pkg/... with -count=1, matching CI
make test-integration                          # run ./pkg/... with the integration build tag
make test-fuzz                                 # invoke go test -fuzz=. -fuzztime=10s ./pkg/...
```

## Code Style

* Follow standard Go formatting (gofmt/goimports)
* Follow import order:
  1. standard lib
  2. external packages
  3. workflows packages (github.com/artisticbones/workflows)
* Error handling: Always check errors with if err != nil { return ... }
* Use structured logging with leveled logging (github.com/go-kit/log)
* Document all exported functions, types, and variables

### Testing

* Always prefer github.com/stretchr/testify/require over github.com/stretchr/testify/assert
* Use table-driven tests when appropriate
