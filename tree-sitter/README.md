# tree-sitter-testscript

A standalone [Tree-sitter](https://tree-sitter.github.io/) grammar for
the testscript scripting language used by this repository (the
script-tests extracted from the go command's script language), including
txtar archives with embedded files.

The grammar is general-purpose and has no dependency on the Go runtime;
editors, structural-search tools and language servers integrate it as
downstream consumers.

## Language summary

A script is a sequence of lines. Each statement is a command name with
space-separated arguments, optionally prefixed by outcome prefixes
(`!` expects failure, `?` tolerates either) and bracketed conditions
(`[GOOS:linux]`, `[!root]`) in any order. Unquoted text expands
`$name` and `${name}` at execution time; single quotes suppress
splitting and expansion, with `''` escaping a quote inside a quoted
fragment. A trailing unquoted `#` starts a comment. A trailing `&` or
`&name` runs the command as a background operation; a trailing `do`
opens a block closed by a bare `end`. A `#` at column zero delimits a
transcript section; an indented `#` line is an inert comment.

In a txtar archive the comment section is the script and `-- NAME --`
markers begin embedded files whose contents are opaque data — they are
never parsed as testscript statements.

## Syntax tree

```
source_file
├─ section_comment          '#' at column zero
├─ comment                  indented full-line '#'
├─ statement
│  ├─ outcome_prefix        '!' | '?'
│  ├─ condition             '[name:suffix]', optionally negated inside
│  ├─ command: unquoted_fragment   (may contain env_ref children)
│  ├─ argument: argument    fragments: unquoted_fragment | quoted_fragment
│  │    └─ env_ref          '$name', '${name}'
│  ├─ line_comment          unquoted '#' to end of line
│  └─ background_marker     trailing '&' or '&name'
├─ block_statement
│  ├─ statement             the header (with its own arguments)
│  ├─ block_opener          trailing 'do'
│  ├─ block_background      trailing 'do &name'
│  ├─ marker_block          trailing '&name do'
│  ├─ … body statements and nested blocks …
│  └─ block_end             bare 'end'
└─ file_section
   ├─ file_marker           '-- NAME --' (filename is the trimmed middle)
   └─ file_content          opaque content_line children
```

Quoted fragments keep their quotes in the node text; `''` inside is the
escape for a literal quote. Environment references appear as `env_ref`
children of unquoted fragments. Filenames stay inside `file_marker`
text (trimmed between the dashes).

## Known divergences from the runtime parser

The Go parser (`parse.go`) is the source of truth; the corpus tests and
the compatibility suite pin the agreement. On malformed input the
grammar reports structure where the runtime reports errors, which is
the intended syntactic/semantic split:

- `!`/`?` duplicates, empty conditions (`[]`), prefix-only lines
  (`!`, `[root]`), tokens around `end` (`end extra`) and a top-level
  bare `end` parse as statements, conditions or ERROR nodes instead of
  failing.
- An unterminated quote surfaces as an ERROR node (inside the
  statement that contains it), mirroring the runtime's parse error.
- Recovery folds runs of broken lines into one ERROR region.
- A header ending in `do` whose block is never closed parses as plain
  statements; the runtime errors on the missing `end`.
- A final `-- NAME --` line without a trailing newline stays content;
  the runtime would start a new empty file.

Terminal markers are boundary-aware external tokens (src/scanner.c):
`do`, `end`, `&name` markers and conditions each look to the end of
the line, so `!echo`, `[a]b`, `&file.txt` and `echo do x` stay
ordinary words, markers and conditions work on the final line of a
file without a trailing newline, and environment references inside
bracket arguments stay visible as `env_ref` children.

## Development

All commands run inside `nix develop` from the repository root:

```sh
just tree-sitter-generate        # evaluate grammar.js, regenerate src/
just tree-sitter-build           # compile the native parser
just tree-sitter-test            # corpus tests
just tree-sitter-parse FILE      # print a syntax tree
just tree-sitter-compat          # differential tests against the Go parser
just tree-sitter-fuzz            # bounded incremental-consistency fuzz (manual)
just tree-sitter-check           # regenerate and diff committed sources
```

Generated sources (`src/parser.c`, `src/grammar.json`,
`src/node-types.json`, `src/tree_sitter/*.h`) are committed; compiled
libraries are not. Regenerating with a different CLI version than the
committed output will fail `just tree-sitter-check` and the flake check.

## Performance

Measured with the 0.27.1 CLI (`tree-sitter parse -q`, no tree
printing), average of three runs, on a 10 KiB / 100 KiB / 1 MiB /
10 MiB script mixing statements, conditions, quoted arguments,
background markers and comments; GOMEMLIMIT=1GiB, address space capped
at 4 GiB:

| input size | parse time | peak RSS |
|-----------:|-----------:|---------:|
| 10 KiB     | 7 ms       | 12 MB    |
| 100 KiB    | 31 ms      | 12 MB    |
| 1 MiB      | 281 ms     | 43 MB    |
| 10 MiB     | 2.53 s     | 371 MB   |

The small sizes are dominated by process startup (~6 ms); from 100 KiB
up the parse is linear in input size at roughly 4 MB/s including tree
construction, and memory scales linearly at roughly 35x the input
(the in-memory syntax tree). No superlinear blowup was observed.

## Packaging

`nix build .#tree-sitter-testscript` builds the grammar through
`tree-sitter.buildGrammar` from the committed generated sources — no
Node.js or regeneration at build time. The result contains the compiled
parser and `queries/highlights.scm`. `nix flake check` additionally
runs the corpus tests and a generated-source drift check.

Downstream consumers call the package with `callPackage` and load the
compiled shared object that `buildGrammar` installs as `parser` with
their tree-sitter runtime; the highlighting queries are at
`queries/highlights.scm`.

## ast-grep rules

`sgconfig.yml` registers the compiled grammar as a custom language, so
[ast-grep](https://ast-grep.github.io/) can scan `.txtar` scripts with
structural rules over the same node kinds the tree-sitter queries use:

```sh
just tree-sitter-build
ast-grep scan -c sgconfig.yml --custom-languages allow script.txtar
```

The showcase rules in `.ast-grep/rules` restrict commands: `sh -c ...`
shell escapes (`no-shell-escape`, error) and `[root]`-gated statements
(`no-root-gate`, warning). Positive and negative cases live in
`.ast-grep/tests/*.txtar`; the repository-root Go test
(`TestASTGrepRules`) builds the parser, materializes every case, runs
`ast-grep scan --json` and asserts the findings. It is part of
`just check`, so CI exercises the rules against the current grammar.
