# Known tree-sitter generator behaviors (0.27.1)

Reproductions for the workarounds embedded in `grammar.js`. Each entry:
minimal grammar, minimal input, expected, actual, and the workaround in
use. Written against tree-sitter CLI 0.27.1 / grammar ABI 14 as pinned
by the flake.

## 1. Negated star before a required newline over-matches

```js
// BROKEN
content_line: $ => token(/[^\n]*\n/),
```

Input `a\n\nb\n` (after a marker token): expected three `content_line`
nodes (`a`, empty, `b`). Actual: the second token spans `\nb\n` — the
loop state of the negated star accepts the newline it is supposed to
exclude, so the token runs to the LAST newline of the run.

```js
// WORKING
content_line: $ => choice(
  token(/[^\n]+\n/),
  token(/\n/),
  token(/[^\n]+/),
),
```

The plus form (excluding the terminator) plus a separate
terminator-only alternative parse line-by-line. Used for
`content_line`; the same shape is used by the section/comment tokens.

Status: reproduced with `tree-sitter/…` probe grammars during
development (2026-12); not checked upstream. The workaround is
confined to one rule.

## 2. DFA minimization merges overlapping tokens and can drop one

```js
section_comment: $ => seq(token(/#[^\n\r]*/), $._newline),
comment: $ => seq(token(/[ \t]+#[^\n\r]*/), $._newline),
```

With both rules present, the generated lexer contained **no accept
state for the comment token at all** — the post-`#` states of the two
patterns were minimized together and only the section token remained,
so indented comments parsed as sections (or errored). Diagnosed by
reading the generated `src/parser.c` (merged state, single
`ACCEPT_TOKEN`).

Workaround: one shared token for the `#` line
(`_hash_line`) with the column-zero vs indented distinction made
structurally (the indented form requires a separator before the same
token). Status: reproduced; not checked upstream.

## 3. Lexical precedence is applied before maximal munch

```js
outcome_prefix: $ => token(prec(1, /[!?]/)),
word: $ => /[!?][^' \t\r\n#$]+/,   // some word that starts with !
```

Input `!echo x`: expected a command named `!echo` (the runtime's
flushArg only treats a *separator-terminated* `!` as a prefix).
Actual: the 1-character `prec(1)` prefix token beat the 4-character
zero-precedence word — precedence is compared before length.

Workaround: word shapes are enumerated by first character in
`_text_run` (so words starting with `!`/`?`/`[` beat or dodge the
short tokens by length), short tokens carry no precedence, and
same-shape overlaps (`!` prefix vs bare `!` argument) are resolved
with a declared conflict plus `prec.dynamic` favoring the prefix
reading at line starts. Status: expected behavior per the docs
("precedence … takes priority over length"); documented here because
it inverts the usual longest-match intuition.

## 4. Aliasing an inline rule expression loses or splits children

```js
// BROKEN: empty argument node
_leading_argument: $ => field("argument", alias(prec.right(seq(...)), $.argument)),
// BROKEN: final comment splits into two nodes
_final_comment: $ => seq($._sep, token(/#[^\n\r]*/)),  // aliased inline elsewhere
```

Aliasing an inline `seq`/`prec` expression either produced a node with
no children or split the match into separate nodes. Workaround: alias a
**named hidden rule** (`alias($._leading_argument_content, $.argument)`);
the node then keeps its children. Status: reproduced; treated as
expected generator behavior (alias documents rule symbols), kept as a
convention.

## 5. External scanner tokens win their parse state outright (0.27.1)

When a parse state expects both an internal token and a valid external
token, the external scanner's successful scan is used regardless of
length or lexical precedence: a 3-byte external condition token beat a
6-byte internal `content_line` token in a LALR-fused state. The
workaround in this grammar is to move every token that can share a
fused state with an external token (`content_line`) into the scanner
itself, and to demote the internal word token to `prec(-1)` so external
tokens (precedence 0) win their same-length word ties. Status:
reproduced; shape-dictated the content-line scanner branch.

## 6. LALR fuses statement items into content states and vice versa

With statement-leading tokens (conditions) declared alongside file
content, the generated table contains states expecting both
`content_line` and `condition`, and script states that expect
`content_line` (visible in `ts_external_scanner_states`). There is no
scanner-visible flag that separates a fused content state from a real
script state, so the discriminator has to be built into the grammar:
content_line became external, and the scanner gates condition on
`!valid_symbols[CONTENT_LINE]` and content on "no marker token valid".
Status: reproduced; drove the scanner gates.

## 7. `tree-sitter parse --edits` is a no-op in the 0.27.1 CLI

`--edits 'row,col|delcount insert'` is accepted, prints the pre-edit
tree only, never mutates the file, and shows the edit in no output
mode (`--stat`, `-q` checked). Incremental-edit tests therefore cannot
be scripted through this CLI. Substitute: `tree-sitter fuzz` does
incremental-vs-fresh comparison internally and works (`just tree-sitter-fuzz`).
Status: reproduced with single-edit minimal inputs.

## 8. State fusion tracks the grammar, not the conflicts

Deleting the declared `conflicts` entries did not dissolve the fused
content/condition states; the fusion comes from the LALR item cores
around `file_section`/statement boundaries. Consequence: grammar-level
restructuring (moving content_line into the scanner) is the only
working fix; conflict-level tweaks are not. Status: reproduced.
