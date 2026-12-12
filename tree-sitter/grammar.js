// Tree-sitter grammar for the testscript scripting language.
//
// The Go parser in the repository root (parse.go) is the source of truth
// for the syntax; the corpus tests under test/corpus characterize it.
//
// Lexical notes:
//   - There are no extras: whitespace is explicit, because argument
//     boundaries, column-zero section comments and indented comments are
//     all whitespace-sensitive.
//   - Every line element consumes its newline. Only the final element of
//     the file may lack one; it aliases to the same node name. This keeps
//     a statement's leading condition and prefix tokens valid only at
//     real line starts, so they can never hijack bracket-shaped or
//     '!'-shaped arguments mid-line.
//   - Unquoted text never contains '#': an unquoted '#' starts a line
//     comment, even when glued to the preceding word.
//   - Single quotes delimit quoted fragments; '' inside a quoted fragment
//     is an escaped quote. The closing quote is required, so unterminated
//     quotes surface as ERROR nodes like the runtime's parse error.

module.exports = grammar({
  name: "testscript",

  rules: {
    source_file: $ => seq(
      repeat($._script_element),
      optional($._final_script_element),
    ),

    _script_element: $ => choice(
      $.section_comment,
      $.comment,
      $.statement,
      $._blank_line,
    ),

    // '#' at column zero delimits a section of the transcript.
    section_comment: $ => seq(
      token(/#[^\n\r]*/),
      $._newline,
    ),

    // An indented full-line '#' is an inert comment, not a section.
    comment: $ => seq(
      token(/[ \t]+#[^\n\r]*/),
      $._newline,
    ),

    // prec.right: a statement extends greedily to the end of its line; a
    // separator after a command belongs to this statement (another
    // argument, or the comment slot), never to a hypothetical next one.
    statement: $ => seq($._statement_body, $._newline),

    // '!' expects the command to fail, '?' tolerates either outcome. No
    // lexical precedence: a '!'- or '?'-leading word ('!echo') must beat
    // the bare prefix by maximal munch.
    outcome_prefix: $ => token(/[!?]/),

    // A whole-word bracketed condition, optionally negated inside. The
    // charset mirrors the runtime's prefix/suffix bracket check, so words
    // like '[a]b]' match as conditions and '[a]b' falls through to a
    // command name. prec resolves the tie against the identically-shaped
    // text-run branch in favor of the condition at line starts; the
    // token is not valid anywhere else.
    condition: $ => token(prec(1, /\[[^ \t\r\n']*\]/)),

    // The command name, as written: quoted or unquoted fragments.
    command: $ => prec.right(repeat1(choice(
      $.unquoted_fragment,
      $.quoted_fragment,
    ))),

    // Fragments of one argument concatenate: adjacent fragments (quoted or
    // not, with no whitespace between) form a single argument. prec.right:
    // an argument extends greedily over adjacent fragments.
    argument: $ => prec.right(repeat1(choice(
      $.unquoted_fragment,
      $.quoted_fragment,
    ))),

    // Unquoted text expands at execution time: '$name' and '${name}' are
    // environment references, a lone '$' is literal. prec.right: runs
    // and references extend greedily within the fragment. The text-run
    // branches enumerate the word shapes by first character, so that
    // '!echo', '[a]b' and '[x]]' stay single words while bare '!', '?'
    // and '[...]' fall out to the prefix and condition tokens.
    unquoted_fragment: $ => prec.right(repeat1(choice(
      $._text_run,
      $.env_ref,
      $._dollar,
    ))),

    _text_run: $ => choice(
      token(/[^'\[!? \t\r\n#$][^' \t\r\n#$]*/),
      token(/[!?][^' \t\r\n#$]+/),
      token(/\[[^\] \t\r\n']+/),
      token(/\[[^\] \t\r\n']*\]/),
      token(/\[[^\] \t\r\n']+\][^' \t\r\n#$]+/),
    ),

    env_ref: $ => choice(
      token(/\$[a-zA-Z0-9_]+/),
      token(/\$\{[^}\r\n]*\}/),
    ),

    _dollar: $ => token("$"),

    quoted_fragment: $ => seq(
      token("'"),
      repeat(choice(
        token(/[^\r\n']+/),
        token("''"),
      )),
      token("'"),
    ),

    line_comment: $ => token(/#[^\n\r]*/),

    // The final line of a file may lack its newline; these alias to the
    // same node names as their newline-terminated counterparts.
    _final_script_element: $ => choice(
      alias($._statement_body, $.statement),
      alias(token(/#[^\n\r]*/), $.section_comment),
      alias(token(/[ \t]+#[^\n\r]*/), $.comment),
    ),

    _statement_body: $ => prec.right(seq(
      optional($._sep),
      // Leading expectation prefixes and conditions, in any order, each
      // followed by a separator.
      repeat(seq(choice($.outcome_prefix, $.condition), $._sep)),
      field("command", $.command),
      repeat(seq($._sep, field("argument", $.argument))),
      optional(seq(optional($._sep), $.line_comment)),
    )),

    _newline: $ => token(/\r?\n/),

    _sep: $ => token(/[ \t\r]+/),

    _blank_line: $ => token(/[ \t\r]*\n/),
  },
});
