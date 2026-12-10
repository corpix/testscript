set shell := ["bash", "-cu"]
set lazy := true

default: check

# vet, then the full test suite with the race detector
check: vet test

test:
  go test -race ./...

vet:
  go vet ./...

fmt:
  gofmt -l -w .
