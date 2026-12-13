set shell := ["bash", "-cu"]
set lazy := true

default: check

# vet, then the full test suite with the race detector, then the
# grammar corpus
check: vet test

# the race detector reserves large virtual ranges and crashes under an
# address-space limit, so the cap wraps only the grammar recipes below,
# never the Go test suite
test:
  go test -race ./...
  just tree-sitter-test

vet:
  go vet ./...

fmt:
  betteralign -fix $(go list ./...)
  golines -m 120 -w $(find . -name '*.go')
  gofumpt -w $(find . -name '*.go')
  goimports -regroup -format-only -local git.tatikoma.dev/corpix/testscript -w $(find . -name '*.go')
  treefmt

# grammar workflows (tree-sitter directory). Every grammar command runs
# under GOMEMLIMIT=1GiB and a 4GiB address-space cap: the parser build
# and the differential suite are verified under these caps locally, and
# CI relies on the caps living here.
grammar-dir := "tree-sitter"
memory-caps := "ulimit -v 4000000; GOMEMLIMIT=1GiB"

# evaluate the JavaScript grammar definition and generate parser sources
tree-sitter-generate:
  cd {{grammar-dir}} && bash -c '{{memory-caps}} tree-sitter generate'

# compile the generated native parser
tree-sitter-build:
  cd {{grammar-dir}} && bash -c '{{memory-caps}} tree-sitter build --output parser.so'

# run the corpus tests
tree-sitter-test:
  cd {{grammar-dir}} && bash -c '{{memory-caps}} tree-sitter test'

# run the parser compatibility tests against the Go parser
tree-sitter-compat:
  bash -c '{{memory-caps}} go test -run "TestTreeSitterCompat" -v .'

# parse a file and print its syntax tree
tree-sitter-parse file:
  cd {{grammar-dir}} && bash -c '{{memory-caps}} tree-sitter parse "{{file}}"'

# bounded incremental-parsing consistency fuzz over the corpus. The fuzz
# seed is random, so this is a stress recipe run by hand, not part of
# just check.
tree-sitter-fuzz:
  cd {{grammar-dir}} && bash -c '{{memory-caps}} tree-sitter fuzz --iterations 25 --edits 5'

# verify that committed generated sources match a fresh generation
tree-sitter-check:
  cd {{grammar-dir}} && bash -c '{{memory-caps}} tree-sitter generate && git diff --exit-code -- src/'
