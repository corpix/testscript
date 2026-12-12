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
      repeat($.file_section),
      optional($._final_script_element),
    ),

    // A txtar file section: the marker line ends the script (the
    // archive's comment section) and everything up to the next marker is
    // opaque file content, never parsed as testscript statements.
    file_section: $ => seq($.file_marker, optional($.file_content)),

    // '-- NAME --' with a non-empty trimmed name, consuming its newline.
    // prec(2) resolves the same-length tie against a content line: inside
    // a file body, a marker-shaped line always starts the next file, as
    // in the runtime's txtar parser. The filename is the trimmed text
    // between the dashes; it stays inside the marker token because a
    // structural split would put a precedence'd '--' literal in
    // competition with statement words.
    file_marker: $ => token(
      prec(2, /--[^\n]*[^\n \t\r\v\f][^\n]* --\r?\n/),
    ),

    // One opaque line of embedded file content. prec(1) keeps content
    // lines ahead of the final-element fallback at EOF; the no-newline
    // variant covers a file whose last line has none. The star form
    // '[^\n]*\n' is deliberately avoided: the generated lexer's loop
    // state for a negated star loses the newline exclusion and swallows
    // following lines. A final marker line without a trailing newline
    // stays content (the runtime would start a new empty file) — the
    // variant that could match it would also match statement prefixes
    // mid-line, so it is left out.
    file_content: $ => repeat1($.content_line),

    content_line: $ => choice(
      token(prec(1, /[^\n]+\n/)),
      token(prec(1, /\n/)),
      token(prec(1, /[^\n]+/)),
    ),

    _script_element: $ => choice(
      $.section_comment,
      $.comment,
      $.statement,
      $.block_statement,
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
    statement: $ => seq($._statement_body, $._statement_terminator),

    // A block statement: a header whose line ends with a block-opening
    // marker, its body, and the closing 'end' line. Dynamic precedence
    // above the plain statement makes 'do' at the end of a header line an
    // opener whenever both readings survive.
    block_statement: $ => prec.dynamic(2, seq(
      alias($._statement_body, $.statement),
      seq($._sep, $._block_opener),
      repeat($._block_body_element),
      $.block_end,
    )),

    _block_opener: $ => choice(
      $.block_opener,
      $.block_background,
      $.marker_block,
    ),

    _block_body_element: $ => choice(
      $.section_comment,
      $.comment,
      $.statement,
      $._blank_line,
      $.block_statement,
    ),

    // 'end' closes the innermost open block. prec breaks the tie against
    // an identical word at a body line start; the token's shape requires
    // whitespace-or-comment-then-newline right after 'end', so longer
    // words ('ends') still win by maximal munch.
    block_end: $ => token(prec(1, /end[ \t\r]*(\n|#[^\n\r]*\n)/)),

    // Trailing block markers, each consuming the rest of its line:
    // 'do' opens a block; 'do &name' opens one owned by the named
    // background operation; '&name do' starts the operation and opens
    // its block. The comment variant keeps 'cmd do # note' a header.
    block_opener: $ => token(/do[ \t\r]*(\n|#[^\n\r]*\n)/),

    block_background: $ => token(
      /do[ \t\r]+&[a-zA-Z_-][a-zA-Z0-9_-]*[ \t\r]*(\n|#[^\n\r]*\n)/,
    ),

    marker_block: $ => token(
      /&[a-zA-Z_-][a-zA-Z0-9_-]*[ \t\r]+do[ \t\r]*(\n|#[^\n\r]*\n)/,
    ),

    // A trailing background marker: anonymous '&' or '&' plus a valid
    // operation name, at the end of the line. Consumes the newline, so
    // it is strictly longer than an identical argument word and wins by
    // maximal munch; mid-line '&name' and shapes like '&&', '&1x' or
    // '&file.txt' stay ordinary arguments. Dynamic precedence over the
    // plain statement keeps the marker reading when both survive.
    background_marker: $ => choice(
      token(/&[ \t\r]*\n/),
      token(/&[a-zA-Z_-][a-zA-Z0-9_-]*[ \t\r]*\n/),
    ),

    _statement_terminator: $ => choice(
      $._newline,
      prec.dynamic(1, seq($._sep, $.background_marker)),
    ),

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

    // prec.right on the fragment runs only: the body itself must stay
    // unbiased — its shift/reduce against the statement terminator is
    // resolved by the declared conflict and dynamic precedence, and a
    // static precedence here would force every separator into the
    // argument path, making trailing markers unreachable.
    _statement_body: $ => seq(
      optional($._sep),
      // Leading expectation prefixes and conditions, in any order, each
      // followed by a separator.
      repeat(seq(choice($.outcome_prefix, $.condition), $._sep)),
      field("command", $.command),
      repeat(seq($._sep, field("argument", $.argument))),
      optional(seq(optional($._sep), $.line_comment)),
    ),

    _newline: $ => token(/\r?\n/),

    _sep: $ => token(/[ \t\r]+/),

    _blank_line: $ => token(/[ \t\r]*\n/),
  },

  // After a command's separator, the body can either keep taking
  // arguments or end so that the terminator (a background marker or a
  // block opener) takes the separator. Both readings run in GLR; the
  // dynamic precedences above pick the marker and block readings when
  // they survive, and the argument reading wins whenever the marker or
  // opener shape fails ('echo do x', 'echo &first x').
  conflicts: $ => [[$._statement_body]],
});
