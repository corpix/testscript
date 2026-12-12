// Tree-sitter grammar for the testscript scripting language.
//
// The Go parser in the repository root (parse.go) is the source of truth
// for the syntax; the corpus tests under test/corpus characterize it.
//
// Lexical notes:
//   - There are no extras: whitespace is explicit, because argument
//     boundaries, column-zero section comments and indented comments are
//     all whitespace-sensitive.
//   - Unquoted text never contains '#': an unquoted '#' starts a line
//     comment, even when glued to the preceding word.
//   - Single quotes delimit quoted fragments; '' inside a quoted fragment
//     is an escaped quote. The closing quote is required, so unterminated
//     quotes surface as ERROR nodes like the runtime's parse error.

module.exports = grammar({
  name: "testscript",

  rules: {
    source_file: $ => repeat($._script_element),

    _script_element: $ => choice(
      $.section_comment,
      $.comment,
      $.statement,
      $._blank_line,
    ),

    // '#' at column zero delimits a section of the transcript.
    section_comment: $ => seq(
      token(/#[^\n\r]*/),
      optional($._newline),
    ),

    // An indented full-line '#' is an inert comment, not a section.
    comment: $ => seq(
      token(/[ \t]+#[^\n\r]*/),
      optional($._newline),
    ),

    // prec.right: a statement extends greedily to the end of its line; a
    // separator after a command belongs to this statement (another
    // argument, or the comment slot), never to a hypothetical next one.
    statement: $ => prec.right(seq(
      optional($._sep),
      field("command", $.unquoted_fragment),
      repeat(seq($._sep, field("argument", $.argument))),
      optional(seq(optional($._sep), $.line_comment)),
      optional($._newline),
    )),

    // Fragments of one argument concatenate: adjacent fragments (quoted or
    // not, with no whitespace between) form a single argument. prec.right:
    // an argument extends greedily over adjacent fragments.
    argument: $ => prec.right(repeat1(choice(
      $.unquoted_fragment,
      $.quoted_fragment,
    ))),

    unquoted_fragment: $ => token(/[^' \t\r\n#]+/),

    quoted_fragment: $ => seq(
      token("'"),
      repeat(choice(
        token(/[^\r\n']+/),
        token("''"),
      )),
      token("'"),
    ),

    line_comment: $ => token(prec(1, /#[^\n\r]*/)),

    _newline: $ => token(/\r?\n/),

    _sep: $ => token(/[ \t\r]+/),

    _blank_line: $ => token(/[ \t\r]*\n/),
  },
});
