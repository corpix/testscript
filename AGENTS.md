# Agents.md

Keep this file current and concise.

testscript is a small, platform-agnostic scripting engine for tests,
extracted from the go command's script language. An `Engine` runs scripts
against a sandboxed working directory through commands and conditions;
consumers register commands and wrap the engine. The language, the
dispatcher, and the execution model live here, and the execution-model
invariants are package documentation in `doc.go` — read them before
changing the engine.

## Architecture

- `parse.go` is the statement and block parser: immutable statements,
  deferred argument expansion, block bodies read through a matching
  `end`.
- `engine.go` owns dispatch and execution: condition evaluation, command
  resolution, handler invocation, outcome evaluation, and background
  initiation.
- `invoke.go` is the invocation surface: `Invocation`, `Call` and
  `Result`, the one nested-execution pipeline, frames, and capture.
- `operations.go` owns the operation lifecycle: reservation, start,
  completion, collection.
- `scope.go` owns scopes: bindings, values, cleanups, and the operation
  registry.
- `state.go` owns the state: environment, output buffers, log, and
  teardown.
- `cmds.go`, with `cmds_posix.go` and `cmds_other.go`, holds the
  built-in commands. `errors.go` owns failure classification and
  expectation evaluation. `conds.go` owns conditions.
- `scripttest/` adapts the engine for `testing.TB`. `internal/` holds
  helpers shared across packages. `tree-sitter/` holds the grammar,
  corpus, and ast-grep integration.

## Working method

- Batches are approved one at a time by the human. Implement only the
  current batch's assignment; do not pull later batches forward.
- One commit per phase of an approved batch. Rationale belongs in the
  commit body, not in comments.
- At the end of a batch a reviewer subagent verifies the range; at most
  five invocations. Restart it after fixing the findings it reported.
- Keep licensing information in the root `LICENSE` file. Do not add,
  copy, or regenerate per-file copyright notices or license headers,
  including when moving or extracting code.

## Code

- Name new methods, functions, and variables with the vocabulary the
  project already uses; an invented synonym for an existing word is a
  defect.
- Define all methods of a type in one source file, including methods
  with value and pointer receivers.
- Keep helper logic at the narrowest scope that owns it. A helper that
  expresses a responsibility of an existing type is a method in that
  type's method file, even when it does not read receiver state. Inline
  single-caller logic, or name it with a local function when naming the
  operation improves readability. Use package-level helpers for
  operations shared within the owning package or required at package
  scope. Put helpers shared across packages in `internal/`.
- Function signatures take at most four parameters; more needs strong
  reasoning. Where sound, factor the parameters into a struct — the
  result must be idiomatic Go.
- Use an enum — a named type with constants and a `String` method —
  where a fixed set of values has enum semantics; strings are for
  free-form text.

## Tests

- Characterize observable behavior only: transcripts, error text and
  framing, and the `!`/`?` outcome matrix. When a change intentionally
  corrects pinned behavior, flip the expectation in the same commit.
- Deterministic: cancellation through the `cancelsleep`/`hang`
  commands, never timers or sleeps; a background test's sleep must not
  be able to finish within the test.
- Composition tests use the public surface only (package
  `testscript_test`); in-package tests are for statement internals.
- Fuzz seeds stay green.

## Environment

- The session runs inside the nix devshell: `go` and `just` are on
  PATH. Never wrap commands in `nix develop -c`; a missing tool is a
  broken devshell — report it instead of nesting.
- `GOTOOLCHAIN=local`: the compiler comes from nixpkgs. Never let go
  download a toolchain; `go.mod` pins the devshell compiler's version
  and must keep no `toolchain` line.
- No new dependencies, ever; `golang.org/x/tools` (txtar) is the only
  one. Run `go mod tidy` only when the human asks for it.

## Verification

```sh
just check   # go vet + go test -race ./... — run before every commit
just test
just vet
just fmt
```

## Git

- Subjects follow `<subsystem>: <what changed>`. The subsystem prefix
  names the area the change is in, not the package or language:
  `parse:` for the statement/block parser, `engine:` for dispatch and
  execution, `operations:` for the operation lifecycle, `scope:` for
  bindings/values/cleanups, `invocation:` for Call/Invoke, `commands:`
  for built-in commands, `wait:`/`background:` for background
  initiation and collection, `scripttest:` for the scripttest package,
  `doc:` for package documentation, `tests:` for pure test changes, and
  `guidelines:` for this file. A change spanning several areas uses the
  dominant one. Never write `script:` or `testscript:` — the package
  name carries no information.
- Stage explicit paths only; never `git add -A` or `git add .`.
- History is local until the human pushes. Rewriting it — rebase,
  filter-branch, reset, amend — only when the human asks for it in the
  session; never push.
- Analysis and implementation reports stay untracked: never add or
  commit one, no `.gitignore` entry, and no commit that mentions one.
- No AI attribution anywhere: no `Co-Authored-By` trailer, no
  "Generated with" line — commits, comments, files, reports.
