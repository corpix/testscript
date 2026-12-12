// Tree-sitter grammar for the testscript scripting language.
//
// The Go parser in the repository root (parse.go) is the source of truth
// for the syntax; the corpus tests under test/corpus characterize it.
//
// Lexical notes:
//   - There are no extras: whitespace is explicit, because argument
//     boundaries, column-zero section comments and indented comments are
//     all whitespace-sensitive.
//   - Terminal markers (background markers, 'do'/'end' forms and
//     conditions) are external tokens scanned with end-of-line lookahead
//     in src/scanner.c: each spans its candidate through the end of the
//     line and recognizes EOF as a boundary, so a marker on the final
//     line of a file without a trailing newline still parses, while
//     '!echo', '[a]b', '&file.txt' and 'echo do x' stay ordinary words.
//     The scanner tokens win their same-length word ties because the
//     generic word token below is demoted to prec(-1): tree-sitter
//     compares lexical precedence before length, so any external token
//     (precedence 0) beats a demoted word at equal length. Content
//     lines are scanner tokens too: the LALR-fused states around file
//     sections expect conditions alongside content, and the scanner's
//     token wins its state outright, so content opacity is enforced by
//     the scanner's gates (conditions decline while content is
//     expected, content declines where a marker is expected).
//   - Unquoted text never contains '#': an unquoted '#' starts a line
//     comment, even when glued to the preceding word.
//   - Single quotes delimit quoted fragments; '' inside a quoted fragment
//     is an escaped quote. The closing quote is required, so unterminated
//     quotes surface as ERROR nodes like the runtime's parse error.

module.exports = grammar({
  name: "testscript",

  // No extras at all: tree-sitter's default is [/\s/], which silently
  // skips newlines and lets indented continuation lines collapse into
  // the preceding statement.
  extras: $ => [],

  // Boundary-aware tokens scanned in src/scanner.c, in scanner enum
  // order.
  externals: $ => [
    $.background_marker,
    $.block_opener,
    $.block_background,
    $.marker_block,
    $.block_end,
    $.condition,
    $.content_line,
  ],

  // The argument-versus-terminator fork (see _statement_body) and the
  // identical '!'-or-'?' tokens (prefix at line start, argument content
  // elsewhere) both need GLR; maximal munch and the dynamic precedences
  // pick the surviving readings.
  conflicts: $ => [
    [$._statement_body],
    [$.outcome_prefix, $._text_run],
  ],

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
    // The three-byte '-- ' prefix is mandatory and the suffix check is
    // byte-exact with no CR trim — the pinned txtar (v0.14.0) does not
    // accept CRLF markers, so '--foo --' is an argument line and a
    // CRLF-terminated marker line is an ordinary statement. The middle
    // must hold at least one byte that is not whitespace (space, tab,
    // CR, VT, FF): a trimmed-empty name is not a marker, matching the
    // scanner's content-line shape test byte for byte. prec(2) breaks
    // the tie with the identically long '--' word shapes at statement
    // positions. The filename is the trimmed text between the dashes;
    // it stays inside the marker token because a structural split would
    // put a precedence'd '--' literal in competition with statement
    // words.
    file_marker: $ => token(
      prec(2, /-- [^\n]*[^\n \t\r\v\f][^\n]* --\n/),
    ),

    // One opaque line of embedded file content, scanned in
    // src/scanner.c: as an external token the scanner can keep the
    // opaque-content reading of a file body ahead of the statement
    // readings that stay grammatically alive around file sections. The
    // no-newline variant covers a file whose last line has none.
    file_content: $ => repeat1($.content_line),

    _script_element: $ => choice(
      $.section_comment,
      $.comment,
      $.statement,
      $.block_statement,
      $._blank_line,
    ),

    // '#' at column zero delimits a section of the transcript; an
    // indented '#' line is an inert comment. The distinction is
    // structural — the indented form requires the leading separator —
    // because two overlapping '#' tokens collide in the generated DFA
    // (minimization drops the comment token entirely).
    section_comment: $ => $._hash_line,

    comment: $ => seq($._sep, $._hash_line),

    // The '#' line text, including its newline. The '[^\n\r]+\n' plus
    // form and the bare-'#' form avoid the negated-star shape whose
    // generated loop state loses the newline exclusion; \r is tolerated
    // before the newline for CRLF files.
    _hash_line: $ => choice(
      token(/#[^\n\r]+\r?\n/),
      token(/#\r?\n/),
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

    _statement_terminator: $ => choice(
      $._newline,
      prec.dynamic(1, seq($._sep, $.background_marker)),
    ),

    // '!' expects the command to fail, '?' tolerates either outcome.
    // prec(1) is shared with the identical bare '!'-or-'?' text-run
    // branch below: equal precedence defers to maximal munch, so
    // '!echo' stays one word while a bare '!' is a prefix at line start
    // and an argument after a command.
    outcome_prefix: $ => token(prec(1, /[!?]/)),

    // Arguments that precede the command name: quoted fragments, or
    // several glued fragments — anything flushArg would not name as the
    // command. Aliased to an argument node so consumers see one
    // argument, not loose fragments.
    _leading_argument: $ => field(
      "argument",
      alias($._leading_argument_content, $.argument),
    ),

    _leading_argument_content: $ => prec.right(seq(
      choice(
        $.quoted_fragment,
        seq($.unquoted_fragment, $.quoted_fragment),
      ),
      repeat(choice($.unquoted_fragment, $.quoted_fragment)),
    )),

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
    // '!echo' stays a single word while bare '!' and '?' fall out to the
    // prefix token.
    unquoted_fragment: $ => prec.right(repeat1(choice(
      $._text_run,
      // A bracket-shaped word: '[' plus runs, environment references
      // and lone dollars, optionally closed by ']'. Condition
      // recognition lives in the external scanner and is only valid at
      // leading positions, so this rule owns bracket words everywhere
      // else — and environment references inside brackets stay visible
      // as env_ref children. '#' is excluded (an unquoted '#' starts a
      // comment, splitting the argument exactly as the runtime's
      // tokenizer does).
      $._bracket_word,
      $.env_ref,
      $._dollar,
    ))),

    _bracket_word: $ => prec.right(seq(
      token("["),
      repeat(choice(
        token(/[^\]# \t\r\n'$]+/),
        $.env_ref,
        $._dollar,
      )),
      optional(token("]")),
    )),

    _text_run: $ => choice(
      // Demoted below the external scanner tokens' precedence 0:
      // tree-sitter compares lexical precedence before length, so a
      // marker token ('do', 'end', '&name') wins its same-length word
      // tie — including at EOF, where there is no newline to make the
      // marker longer. The demotion never takes a word away from a word
      // reading: the scanner only fires when the runtime would also
      // strip the marker, and declines everywhere else ('!echo',
      // 'endless', '&file.txt').
      token(prec(-1, /[^'\[!? \t\r\n#$][^' \t\r\n#$]*/)),
      token(prec(1, /[!?][^' \t\r\n#$]+/)),
      token(prec(1, /[!?]/)),
    ),

    env_ref: $ => choice(
      token(/\$[a-zA-Z0-9_]+/),
      // Braced references exclude argument separators, quotes and '#':
      // the runtime's tokenizer splits '${a b}' into two arguments and
      // '#${b}' into an argument plus a comment before expansion ever
      // sees them.
      token(/\$\{[^} \t\r\n'#]*\}/),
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
    // same node names as their newline-terminated counterparts. The
    // indented form requires its separator, keeping the two disjoint.
    // A whitespace-only final line is invisible, like a blank line.
    _final_script_element: $ => choice(
      alias($._statement_body, $.statement),
      alias($._final_section_comment, $.section_comment),
      alias($._final_comment, $.comment),
      $._sep,
    ),

    _final_section_comment: $ => token(/#[^\n\r]*/),

    _final_comment: $ => seq($._sep, token(/#[^\n\r]*/)),

    // prec.right on the fragment runs only: the body itself must stay
    // unbiased — its shift/reduce against the statement terminator is
    // resolved by the declared conflict and dynamic precedence, and a
    // static precedence here would force every separator into the
    // argument path, making trailing markers unreachable.
    // The statement body: leading expectation prefixes and conditions,
    // then any arguments that cannot serve as a command name (quoted, or
    // several glued fragments), then the command, then the rest. The
    // runtime names the command from the first single unquoted fragment,
    // so a quoted '[ ]' before 'echo' is an argument, not the command.
    _statement_body: $ => seq(
      optional($._sep),
      // Leading expectation prefixes, conditions and non-name arguments,
      // in any order, each followed by a separator. Dynamic precedence
      // keeps the prefix reading of a bare '!'-or-'?' token ahead of the
      // identical word reading when both survive.
      repeat(seq(
        prec.dynamic(1, choice($.outcome_prefix, $.condition, $._leading_argument)),
        $._sep,
      )),
      field("command", $.unquoted_fragment),
      repeat(seq($._sep, field("argument", $.argument))),
      // Trailing whitespace stays part of the statement, like the
      // runtime's separator handling.
      optional(choice(
        seq(optional($._sep), $.line_comment),
        $._sep,
      )),
    ),

    _newline: $ => token(/\r?\n/),

    _sep: $ => token(/[ \t\r]+/),

    _blank_line: $ => token(/[ \t\r]*\n/),
  },
});
