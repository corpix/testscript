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

# tree-sitter grammar workflows (tree-sitter directory)
tsdir := "tree-sitter"

# evaluate the JavaScript grammar definition and generate parser sources
ts-generate:
  cd {{tsdir}} && tree-sitter generate

# compile the generated native parser
ts-build:
  cd {{tsdir}} && tree-sitter build --output parser.so

# run the corpus tests
ts-test:
  cd {{tsdir}} && tree-sitter test

# run the parser compatibility tests against the Go parser
ts-compat:
  go test -run 'TestTreeSitterCompat' -v .

# parse a file and print its syntax tree
ts-parse file:
  cd {{tsdir}} && tree-sitter parse "{{file}}"

# bounded incremental-parsing consistency fuzz over the corpus. The fuzz
# seed is random, so this is a stress recipe run by hand, not part of
# just check.
ts-fuzz:
  cd {{tsdir}} && tree-sitter fuzz --iterations 25 --edits 5

# verify that committed generated sources match a fresh generation
ts-check:
  cd {{tsdir}} && tree-sitter generate && git diff --exit-code -- src/
