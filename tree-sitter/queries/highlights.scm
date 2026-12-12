; Syntax highlighting for the testscript scripting language and its
; txtar archives.

; Comments: column-zero section headers, indented full-line comments,
; and trailing line comments.
(section_comment) @comment
(comment) @comment
(line_comment) @comment

; Quoted fragments are strings; '' escapes a quote.
(quoted_fragment) @string

; Environment references: $name and ${name}.
(env_ref) @variable

; Expectation prefixes: '!' expects failure, '?' tolerates either.
(outcome_prefix) @keyword.operator

; Conditions gate a command: [GOOS:linux], [!root], [exec:sh].
(condition) @attribute

; The command name.
(statement command: (unquoted_fragment) @function.call)

; Trailing background and block markers, and the block closer.
(background_marker) @keyword.operator
(block_opener) @keyword
(block_background) @keyword
(marker_block) @keyword
(block_end) @keyword

; txtar archive markers carry the embedded filename.
(file_marker) @label
