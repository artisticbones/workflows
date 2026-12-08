# AGENTS.md

Instructions file for coding agents.

## Environment Setup

* Use the minimum Go version specified in go.mod
* Warn the user about an old Go version
* The project uses GNU make for building binaries and images. See Makefile

## Commands

### Tests

```bash
go test -v ./...                               # run all tests with Go directly
go test -v ./pkg/...                           # run Looper package tests
go test -v ./pkg/<pkg>/...                     # run tests in specific package
go test -v -test.run TestName ./pkg/<pkg>/...  # run a specific test
```

For full verification use dedicated make targets (only when requested).

```bash
make test                                      # run full test suite
make test-integration                          # run integration test suite
make test-fuzz                                 # run fuzz tests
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
