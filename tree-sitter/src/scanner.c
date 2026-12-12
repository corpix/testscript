// External scanner for the testscript grammar.
//
// Replaces the committed DSL terminal tokens with boundary-aware
// equivalents. The internal lexer cannot look past a candidate token:
// lexical precedence is applied before maximal munch, so a precedence'd
// token would shadow ordinary arguments ('!echo', '[a]b', '&file.txt',
// 'echo do x'), and an unprecedenced one always loses its word tie.
// The scanner decides each token by looking through the candidate to
// the end of the line, which is exactly what the runtime does when it
// strips trailing 'do' and '&name' markers in parseStmt:
//
//   BACKGROUND_MARKER  '&' with an optional operation name whose line
//                      ends here: '&', '&name', each optionally followed
//                      by whitespace and a '#' comment
//   BLOCK_OPENER       'do' whose line ends here
//   BLOCK_BACKGROUND   'do &name' (name optional) whose line ends here
//   MARKER_BLOCK       '&name do' (name optional) whose line ends here
//   BLOCK_END          'end' with optional leading indentation, whose
//                      line ends here
//   CONDITION          a complete bracket-shaped word '[…]' — the ']' is
//                      followed by a separator or EOF, so '[a]b' and
//                      "[a]'b'" stay ordinary words while '[unix] echo'
//                      keeps the condition
//
// Each marker token spans its candidate, the trailing whitespace and
// the terminator — a '#' comment through the newline, or the newline —
// and at EOF it simply stops there. That last case is the reason this
// scanner exists: the DSL tokens required a newline, so a marker on a
// file's final line without a trailing newline fell back to its word
// reading. Token spans otherwise match the committed DSL tokens byte
// for byte, so the corpus trees are unchanged.
//
// Token text is scanned with content advances (skip=false); only the
// boundary lookahead peeks past the mark. On any mismatch the scan
// returns false and tree-sitter rewinds, letting the ordinary word
// token take over ('echo do x', 'endless', '&&', '&1x').

#include "tree_sitter/parser.h"
#include <stdbool.h>

enum TokenType {
  BACKGROUND_MARKER,
  BLOCK_OPENER,
  BLOCK_BACKGROUND,
  MARKER_BLOCK,
  BLOCK_END,
  CONDITION,
  CONTENT_LINE,
};

void *tree_sitter_testscript_external_scanner_create(void) {
  return NULL;
}

void tree_sitter_testscript_external_scanner_destroy(void *payload) {
  (void)payload;
}

unsigned tree_sitter_testscript_external_scanner_serialize(void *payload,
                                                           char *buffer) {
  (void)payload;
  (void)buffer;
  return 0;
}

void tree_sitter_testscript_external_scanner_deserialize(void *payload,
                                                         const char *buffer,
                                                         unsigned length) {
  (void)payload;
  (void)buffer;
  (void)length;
}

static bool is_space(int32_t c) {
  return c == ' ' || c == '\t' || c == '\r';
}

// Operation-name characters, matching the runtime's validOperationName:
// letters, digits, underscores and hyphens, not starting with a digit.
static bool is_name_start(int32_t c) {
  return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' ||
         c == '-';
}

static bool is_name_char(int32_t c) {
  return is_name_start(c) || (c >= '0' && c <= '9');
}

// Consume the rest of the line as token content: whitespace, then either
// a '#' comment through its newline or a bare newline. At EOF there is
// nothing left and the caller's mark stands. Reports whether a
// terminator (or EOF) was reached; a following word char ('do x',
// 'do &a b') is a refusal.
static bool scan_line_tail(TSLexer *lexer) {
  while (is_space(lexer->lookahead)) {
    lexer->advance(lexer, false);
    lexer->mark_end(lexer);
  }
  if (lexer->lookahead == '#') {
    while (!lexer->eof(lexer) && lexer->lookahead != '\n') {
      lexer->advance(lexer, false);
    }
    if (lexer->lookahead == '\n') {
      lexer->advance(lexer, false);
    }
    lexer->mark_end(lexer);
    return true;
  }
  if (lexer->lookahead == '\n') {
    lexer->advance(lexer, false);
    lexer->mark_end(lexer);
    return true;
  }
  return lexer->eof(lexer);
}

bool tree_sitter_testscript_external_scanner_scan(void *payload,
                                                  TSLexer *lexer,
                                                  const bool *valid_symbols) {
  (void)payload;
  if (!(valid_symbols[BACKGROUND_MARKER] || valid_symbols[BLOCK_OPENER] ||
        valid_symbols[BLOCK_BACKGROUND] || valid_symbols[MARKER_BLOCK] ||
        valid_symbols[BLOCK_END] || valid_symbols[CONDITION] ||
        valid_symbols[CONTENT_LINE]))
    return false;

  // CONTENT_LINE: one opaque line of embedded file content, through its
  // newline or to EOF. An external token here keeps the opaque-content
  // reading of a file body ahead of the statement readings that stay
  // grammatically alive around file sections (the scanner's token wins
  // its state outright, so the condition token must never fire while
  // content is expected — see its gate below). The gate on the marker
  // tokens keeps the token out of the script states that LALR fuses
  // with content states: real content states expect nothing but
  // content and conditions. A line with the file marker shape is
  // declined so the internal file_marker token lexes instead; its shape
  // test mirrors file_marker's regex exactly, so a '-- '-prefixed line
  // that is not a marker (CRLF-terminated, or no ' --' suffix) still
  // comes out as content.
  if (valid_symbols[CONTENT_LINE] && !valid_symbols[BACKGROUND_MARKER] &&
      !valid_symbols[BLOCK_OPENER] && !valid_symbols[BLOCK_BACKGROUND] &&
      !valid_symbols[MARKER_BLOCK] && !valid_symbols[BLOCK_END] &&
      !lexer->eof(lexer)) {
    bool marker_shape = false;
    if (lexer->lookahead == '-') {
      int32_t window[4] = {0, 0, 0, 0};
      bool prefix = true;
      bool has_name = false;
      unsigned seen = 0;
      while (!lexer->eof(lexer) && lexer->lookahead != '\n') {
        int32_t c = lexer->lookahead;
        if (seen == 0 && c != '-')
          prefix = false;
        if (seen == 1 && c != '-')
          prefix = false;
        if (seen == 2 && c != ' ')
          prefix = false;
        window[0] = window[1];
        window[1] = window[2];
        window[2] = window[3];
        window[3] = c;
        seen++;
        // has_name tracks the middle slice (everything between the
        // '-- ' prefix and the final ' --'), mirroring the txtar
        // marker's TrimSpace check: a name byte is any byte that is
        // not whitespace. window[0] at seen >= 7 walks exactly that
        // slice, three bytes behind the current position.
        if (seen >= 7 && window[0] != ' ' && window[0] != '\t' &&
            window[0] != '\r' && window[0] != '\v' && window[0] != '\f')
          has_name = true;
        lexer->advance(lexer, false);
      }
      bool at_eof = lexer->eof(lexer);
      if (prefix && seen >= 7 && !at_eof && has_name && window[1] == ' ' &&
          window[2] == '-' && window[3] == '-') {
        // '-- ' prefix, a non-empty trimmed name, and a ' --' suffix on
        // a newline-terminated line is the file marker's shape: decline
        // and let file_marker lex.
        marker_shape = true;
      }
      if (marker_shape)
        return false;
      if (!at_eof) {
        lexer->advance(lexer, false); // the newline
      }
      lexer->mark_end(lexer);
      lexer->result_symbol = CONTENT_LINE;
      return true;
    }
    // Plain content: consume through the newline, or to EOF.
    while (!lexer->eof(lexer) && lexer->lookahead != '\n') {
      lexer->advance(lexer, false);
    }
    if (!lexer->eof(lexer)) {
      lexer->advance(lexer, false);
    }
    lexer->mark_end(lexer);
    lexer->result_symbol = CONTENT_LINE;
    return true;
  }

  // CONDITION: '[' plus a bracket word whose ']' is followed by a
  // separator, a comment or EOF. A word char after ']' keeps the word
  // going ('[a]b'), and a glued quote does too ("[a]'b'"): both decline
  // so the bracket-word argument rules take over. The token is only
  // valid where no file content is expected, so the content gate above
  // keeps bracket-shaped content lines opaque.
  if (valid_symbols[CONDITION] && !valid_symbols[CONTENT_LINE] &&
      lexer->lookahead == '[') {
    lexer->advance(lexer, false);
    bool closed = false;
    for (;;) {
      int32_t c = lexer->lookahead;
      if (lexer->eof(lexer) || c == '\'' || c == '#' || is_space(c) ||
          c == '\n')
        break;
      closed = c == ']';
      lexer->advance(lexer, false);
    }
    if (!closed || lexer->lookahead == '\'')
      return false;
    lexer->mark_end(lexer);
    lexer->result_symbol = CONDITION;
    return true;
  }

  // BACKGROUND_MARKER / MARKER_BLOCK: '&' with an optional operation
  // name. '&name do' (whitespace before 'do' required) is the marker
  // plus opener pair; otherwise the line must end right after the
  // marker for it to count ('&', '&name', each with an optional
  // comment). '&&' and '&1x' decline: their names are not valid.
  if (lexer->lookahead == '&' &&
      (valid_symbols[BACKGROUND_MARKER] || valid_symbols[MARKER_BLOCK])) {
    lexer->advance(lexer, false);
    if (is_name_start(lexer->lookahead)) {
      lexer->advance(lexer, false);
      while (is_name_char(lexer->lookahead))
        lexer->advance(lexer, false);
    }
    if (valid_symbols[MARKER_BLOCK] && is_space(lexer->lookahead)) {
      while (is_space(lexer->lookahead)) {
        lexer->advance(lexer, false);
        lexer->mark_end(lexer);
      }
      if (lexer->lookahead == 'd') {
        lexer->advance(lexer, false);
        if (lexer->lookahead == 'o') {
          lexer->advance(lexer, false);
          lexer->mark_end(lexer);
          if (scan_line_tail(lexer)) {
            lexer->result_symbol = MARKER_BLOCK;
            return true;
          }
        }
        // '&name do' that does not end its line: neither the pair nor a
        // bare marker fits ('& do x' is a command and arguments at the
        // runtime too).
        return false;
      }
      // No 'do' after the whitespace: the whitespace is already token
      // content in the background marker's shape, so fall through.
    }
    // Background marker: whitespace is already part of the token shape,
    // and a bare '&' may end the line without any.
    lexer->mark_end(lexer);
    if (valid_symbols[BACKGROUND_MARKER] && scan_line_tail(lexer)) {
      lexer->result_symbol = BACKGROUND_MARKER;
      return true;
    }
    return false;
  }

  // BLOCK_OPENER / BLOCK_BACKGROUND: 'do' ending its line, or 'do'
  // followed by whitespace and a background marker ('do &name') ending
  // it. A following word char declines; 'do' then reads as an ordinary
  // word ('do&' glues into that word too — the runtime never strips a
  // zero-whitespace 'do&' pair).
  if (lexer->lookahead == 'd' &&
      (valid_symbols[BLOCK_OPENER] || valid_symbols[BLOCK_BACKGROUND])) {
    lexer->advance(lexer, false);
    if (lexer->lookahead != 'o')
      return false;
    lexer->advance(lexer, false);
    lexer->mark_end(lexer);
    bool had_space = false;
    while (is_space(lexer->lookahead)) {
      had_space = true;
      lexer->advance(lexer, false);
      lexer->mark_end(lexer);
    }
    if (had_space && valid_symbols[BLOCK_BACKGROUND] &&
        lexer->lookahead == '&') {
      lexer->advance(lexer, false);
      if (is_name_start(lexer->lookahead)) {
        lexer->advance(lexer, false);
        while (is_name_char(lexer->lookahead))
          lexer->advance(lexer, false);
      }
      lexer->mark_end(lexer);
      if (scan_line_tail(lexer)) {
        lexer->result_symbol = BLOCK_BACKGROUND;
        return true;
      }
      return false;
    }
    if (valid_symbols[BLOCK_OPENER] && scan_line_tail(lexer)) {
      lexer->result_symbol = BLOCK_OPENER;
      return true;
    }
    return false;
  }

  // BLOCK_END: optional leading indentation (token content, matching
  // the committed token span), then 'end' ending its line. The
  // indentation must be content so an indented 'end' out-lengths the
  // word even at EOF, where there is no newline to span. The gate
  // admits whitespace because indented 'end' lines start with it.
  if (valid_symbols[BLOCK_END] &&
      (lexer->lookahead == 'e' || is_space(lexer->lookahead))) {
    while (is_space(lexer->lookahead)) {
      lexer->advance(lexer, false);
      lexer->mark_end(lexer);
    }
    if (lexer->lookahead != 'e')
      return false;
    lexer->advance(lexer, false);
    if (lexer->lookahead != 'n')
      return false;
    lexer->advance(lexer, false);
    if (lexer->lookahead != 'd')
      return false;
    lexer->advance(lexer, false);
    lexer->mark_end(lexer);
    if (scan_line_tail(lexer)) {
      lexer->result_symbol = BLOCK_END;
      return true;
    }
    return false;
  }

  return false;
}
