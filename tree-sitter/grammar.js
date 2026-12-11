// Tree-sitter grammar for the testscript scripting language.
//
// Placeholder skeleton: grown into the full grammar by the lexical,
// statement, control-structure and archive batches. Syntax facts are
// characterized by the Go parser in the repository root, which is the
// source of truth.

module.exports = grammar({
  name: "testscript",

  rules: {
    source_file: $ => repeat($.line),

    line: $ => /[^\n]*\n?/,
  },
});
