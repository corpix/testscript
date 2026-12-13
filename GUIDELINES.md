# Repository Guidelines

**No AI attribution anywhere: no `Co-Authored-By` trailer, no "Generated with"
line — commits, comments, files, reports.**

## Working method

- Keep licensing information in the root `LICENSE` file. Do not add, copy, or
  regenerate per-file copyright notices or license headers, including when
  moving or extracting code.
- Batches are approved one at a time by the human. Implement only the current
  batch's assignment; do not pull later batches forward.
- One commit per phase of an approved batch. Subjects follow history:
  `<subsystem>: <what changed>`. Rationale belongs in the body, not in
  comments.
- The subsystem prefix names the area the change is in, not the package or
  language: `parse:` for the statement/block parser, `engine:` for
  dispatch and execution, `operations:` for the operation lifecycle,
  `scope:` for bindings/values/cleanups, `invocation:` for Call/Invoke,
  `commands:` for built-in commands, `wait:`/`background:` for background
  initiation and collection, `scripttest:` for the scripttest package,
  `doc:` for package documentation, `tests:` for pure test changes, and
  `guidelines:` for this file. A change spanning several areas uses the
  dominant one. Never write `script:` or `testscript:` — the package name
  carries no information.
- Stage explicit paths only; never `git add -A` or `git add .`.
- Analysis and implementation reports stay untracked: never add or commit
  one, no `.gitignore` entry, no commit that mentions it.
- History is local until the human pushes. Rewriting it (rebase,
  filter-branch, reset, amend) only when the human asks for it in the session;
  never push.
- At the end of a batch a reviewer subagent verifies the range; at most five
  invocations — restart it after fixing the findings it reported.
- The execution-model invariants are package documentation (doc.go); read
  them before changing the engine.

## Environment

- The session already runs inside the nix devshell: `go` and `just` are on
  PATH. Never wrap commands in `nix develop -c`; a missing tool is a broken
  devshell — report it instead of nesting.
- `GOTOOLCHAIN=local`: the compiler comes from nixpkgs. Never let go download
  a toolchain; `go.mod` pins the devshell compiler's version and must keep no
  `toolchain` line.
- No new dependencies, ever; `golang.org/x/tools` (txtar) is the only one.
  `go mod tidy` only when the human asks for it.

## Commands

```sh
just check   # go vet + go test -race ./... — run before every commit
just test    just vet    just fmt
```

## Naming and signatures

- Name new methods, functions and variables with the vocabulary the project
  already uses; an invented synonym for an existing word is a defect.
- Define all methods of a type in one source file, including methods with
  value and pointer receivers.
- Keep helper logic at the narrowest scope that owns it. When a helper
  expresses a responsibility of an existing type, define it as a method in
  that type's method file, even if it does not read receiver state. For logic
  owned by a single caller, inline it or use a local function when naming the
  operation improves readability. Use package-level helpers for operations
  shared within the owning package or required at package scope. Place
  helpers shared across packages in the appropriate `internal/` package.
- Function signatures take at most four parameters; more needs strong
  reasoning. Where sound, factor the parameters into a struct — the resulting
  shape must be idiomatic Go.
- Use an enum — a named type with constants and a `String` method — where a
  fixed set of values has enum semantics; strings are for free-form text.

## Tests

- Characterize observable behavior only: transcripts, error text and framing,
  the `!`/`?` outcome matrix. When a change intentionally corrects pinned
  behavior, flip the expectation in the same commit.
- Deterministic: cancellation through the `cancelsleep`/`hang` commands,
  never timers or sleeps; a background test's sleep must not be able to
  finish within the test.
- Composition tests use the public surface only (`package script_test`);
  in-package tests are for statement internals.
- `just check` green before every commit; fuzz seeds stay green.
