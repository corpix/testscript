package testscript

import (
	"bufio"
	"fmt"
	"io"
	"iter"
	"strings"
)

// A SourcePosition identifies one byte of the original script source.
// Line and Column are one-based, and Column counts bytes within the line;
// Offset is the zero-based byte offset from the start of the script, so
// CRLF line endings contribute both bytes. End positions are exclusive:
// they name the byte after the last byte of the span, and
// script[loc.Start.Offset:loc.End.Offset] is the span itself. The zero
// SourcePosition is not a position: [SourceLocation.Valid] reports whether
// a location was recorded, and programmatic statements carry none.
type SourcePosition struct {
	Line   int
	Column int
	Offset int
}

// Valid reports whether the position was recorded by the parser.
func (p SourcePosition) Valid() bool { return p.Line > 0 }

func (p SourcePosition) String() string {
	return fmt.Sprintf("%d:%d(%d)", p.Line, p.Column, p.Offset)
}

// A SourceLocation is a half-open byte span of one script file: the exact
// place a statement, an argument, or a delimiter was written. Locations
// refer to the original script regardless of how often a block executes or
// how a structural command selects its fragments.
type SourceLocation struct {
	File  string
	Start SourcePosition
	End   SourcePosition
}

// Valid reports whether the location was recorded by the parser.
func (l SourceLocation) Valid() bool { return l.Start.Valid() && l.End.Valid() }

func (l SourceLocation) String() string {
	if !l.Valid() {
		return "?"
	}
	if l.Start.Line == l.End.Line {
		return fmt.Sprintf("%s:%d:%d-%d", l.File, l.Start.Line, l.Start.Column, l.End.Column)
	}
	return fmt.Sprintf("%s:%d:%d-%d:%d", l.File, l.Start.Line, l.Start.Column, l.End.Line, l.End.Column)
}

// A Fragment is one piece of an [Arg]: a run of text that was either written
// quoted (and is therefore never expanded) or unquoted.
type Fragment struct {
	Text string

	// Location is the fragment's exact span in the original script.
	// Programmatic fragments carry no location.
	Location SourceLocation
	Quoted   bool
}

// An Arg is a single unexpanded command argument: the argument as it was
// written in the script, split into quoted and unquoted fragments.
//
// Expansion is deferred to execution time, so an Arg can be expanded
// repeatedly against different environments.
type Arg []Fragment

// Literal returns an Arg holding the literal text, equivalent to an argument
// written quoted in a script: it is never expanded.
func Literal(text string) Arg {
	return Arg{{Text: text, Quoted: true}}
}

// Location returns the span covered by the argument's recorded fragments,
// from the first located fragment's start to the last located fragment's
// end. An argument without recorded fragments reports an invalid location.
// The written span of an argument — including its quotes — is the
// statement's [Statement.ArgLocation].
func (arg Arg) Location() SourceLocation {
	var loc SourceLocation
	for _, frag := range arg {
		if !frag.Location.Valid() {
			continue
		}
		if !loc.Valid() {
			loc.File = frag.Location.File
			loc.Start = frag.Location.Start
		}
		loc.End = frag.Location.End
	}
	return loc
}

// Ref reports whether the argument is an operation reference — an unquoted
// argument of the form *name, naming an operation started by another
// statement — and its name. Quoted arguments are never references, and the
// name obeys the operation-name rules: letters, digits, underscores and
// hyphens, not starting with a digit.
func (arg Arg) Ref() (name string, ok bool) {
	if len(arg) != 1 || arg[0].Quoted {
		return "", false
	}
	text := arg[0].Text
	if len(text) < 2 || text[0] != '*' || !validOperationName(text[1:]) {
		return "", false
	}
	return text[1:], true
}

// Text returns the unexpanded text of the argument: its fragments joined.
// Quoting is dropped — the quoted/unquoted distinction lives on the
// fragments — and expansion never happens here.
func (arg Arg) Text() string {
	var sb strings.Builder
	for _, frag := range arg {
		sb.WriteString(frag.Text)
	}
	return sb.String()
}

// argTexts returns the unexpanded texts of the arguments.
func argTexts(args []Arg) []string {
	texts := make([]string, len(args))
	for i, arg := range args {
		texts[i] = arg.Text()
	}
	return texts
}

// cloneArgs deep-copies arguments, including their fragment slices, so that
// mutations of a dispatch frame's Raw view cannot reach the statement the
// arguments were parsed into, or the caller's slices.
func cloneArgs(args []Arg) []Arg {
	out := make([]Arg, len(args))
	for i, arg := range args {
		out[i] = make(Arg, len(arg))
		copy(out[i], arg)
	}
	return out
}

// An Expectation is the outcome a statement asks for: the '!' prefix expects
// failure, the '?' prefix tolerates either outcome, and a statement without
// a prefix expects success. The engine evaluates every statement's outcome
// against its expectation; only classified operation and assertion failures
// satisfy a negative assertion or are tolerated.
type Expectation int

const (
	// ExpectSuccess is the default expectation, without a prefix.
	ExpectSuccess Expectation = iota
	// ExpectFailure is the '!' prefix: the command must fail.
	ExpectFailure
	// ExpectEither is the '?' prefix: the command may fail.
	ExpectEither
)

func (e Expectation) String() string {
	switch e {
	case ExpectFailure:
		return "failure"
	case ExpectEither:
		return "either"
	case ExpectSuccess:
		return "success"
	default:
		return fmt.Sprintf("Expectation(%d)", int(e))
	}
}

// prefix returns the script spelling of the expectation: the '!' or '?'
// the statement was written with, or the empty string for the default.
func (e Expectation) prefix() string {
	switch e {
	case ExpectFailure:
		return "!"
	case ExpectEither:
		return "?"
	default:
		return ""
	}
}

// A CondGuard is one bracketed condition declaration of a statement: the
// statement runs only when every condition on it applies — or, for a
// negated guard, does not apply.
type CondGuard struct {
	// Tag is the condition name, with its colon-separated suffix when the
	// condition is a prefix condition: "GOOS:linux".
	Tag string

	// Location is the exact span of the bracketed declaration, including
	// the brackets and any negation.
	Location SourceLocation

	// Negated reports the '!' written inside the brackets.
	Negated bool
}

func (c CondGuard) String() string {
	if c.Negated {
		return "[!" + c.Tag + "]"
	}
	return "[" + c.Tag + "]"
}

// A Statement is one parsed statement of a block: an immutable view of the
// parser's representation, carrying the command name, the unexpanded
// arguments, the nested block, the declaration metadata, and the exact
// source locations. Statements returned by [Block.Statements] and
// [Block.At] share the parser's representation and cannot modify it; the
// zero Statement holds nothing and reports empty metadata and invalid
// locations.
type Statement struct {
	stmt *stmt
}

// Name returns the command name as written.
func (s Statement) Name() string {
	if s.stmt == nil {
		return ""
	}
	return s.stmt.name
}

// Args returns the unexpanded arguments as written, each split into its
// quoted and unquoted fragments. The returned slice is a copy: mutating it
// cannot change the parsed statement, and every execution of a block
// expands the arguments anew against the environment current at that time.
func (s Statement) Args() []Arg {
	if s.stmt == nil {
		return nil
	}
	return cloneArgs(s.stmt.args)
}

// Block returns the nested block of a block header, or nil for an ordinary
// statement. A supplied but empty block is distinct from an absent one:
// [Block.Empty] identifies the empty case, and the returned block is
// immutable.
func (s Statement) Block() *Block {
	if s.stmt == nil {
		return nil
	}
	return s.stmt.body
}

// Conditions returns the bracketed condition declarations guarding the
// statement. The returned slice is a copy.
func (s Statement) Conditions() []CondGuard {
	if s.stmt == nil || len(s.stmt.conds) == 0 {
		return nil
	}
	return append(make([]CondGuard, 0, len(s.stmt.conds)), s.stmt.conds...)
}

// Expectation returns the outcome the statement asks for: the '!' or '?'
// prefix, or the default expectation of success.
func (s Statement) Expectation() Expectation {
	if s.stmt == nil {
		return ExpectSuccess
	}
	return s.stmt.want
}

// Background reports the trailing & marker: the statement asked for
// background execution.
func (s Statement) Background() bool {
	return s.stmt != nil && s.stmt.background
}

// OperationName returns the name a trailing &name marker gave the
// statement's background operation, or the empty string for an anonymous
// one.
func (s Statement) OperationName() string {
	if s.stmt == nil {
		return ""
	}
	return s.stmt.opName
}

// Location returns the span of the whole statement as written: from its
// first token — a prefix, a condition, or the command name — through its
// last argument or trailing marker and, for a block header, through the
// matching end delimiter.
func (s Statement) Location() SourceLocation {
	if s.stmt == nil {
		return SourceLocation{}
	}
	return s.stmt.loc
}

// HeaderLocation returns the span of the statement's command words: from
// its first token through its last argument, excluding the trailing do and
// background markers of a block header. Structural commands validate
// declarations against this span.
func (s Statement) HeaderLocation() SourceLocation {
	if s.stmt == nil {
		return SourceLocation{}
	}
	return s.stmt.header
}

// OpenLocation returns the span of the do delimiter of a block header, or
// an invalid location for an ordinary statement.
func (s Statement) OpenLocation() SourceLocation {
	if s.stmt == nil {
		return SourceLocation{}
	}
	return s.stmt.open
}

// CloseLocation returns the span of the end delimiter that closed a block
// header's body, or an invalid location for an ordinary statement.
func (s Statement) CloseLocation() SourceLocation {
	if s.stmt == nil {
		return SourceLocation{}
	}
	return s.stmt.close
}

// Text returns the statement's source line as written, without the line
// terminator.
func (s Statement) Text() string {
	if s.stmt == nil {
		return ""
	}
	return strings.TrimSuffix(s.stmt.text, "\r")
}

// ArgLocation returns the written span of the argument at index i,
// including its quotes: from the argument's first written byte to one past
// its last. An index outside the statement's arguments panics, like a
// slice index.
func (s Statement) ArgLocation(i int) SourceLocation {
	var n int
	if s.stmt != nil {
		n = len(s.stmt.argLocs)
	}
	if i < 0 || i >= n {
		panic(
			fmt.Sprintf(
				"testscript: statement argument index %d out of range for %d arguments",
				i,
				len(s.stmt.argLocs),
			),
		)
	}
	return s.stmt.argLocs[i]
}

// A stmt is a parsed statement: everything about one script line except the
// expanded form of its arguments.
//
// A stmt is immutable after parsing. It can be executed repeatedly, and its
// arguments are expanded anew for each execution against the environment
// current at that time.
type stmt struct {
	body   *Block      // the block body, when the header opens one
	file   string      // the script file
	text   string      // the source line, as written
	name   string      // the name of the command; must be non-empty
	opName string      // operation name from a trailing &name marker; empty for anonymous
	conds  []CondGuard // all must be satisfied
	args   []Arg       // arguments following name, unexpanded

	argLocs []SourceLocation // the written span of each argument, quotes included

	// loc is the whole statement's span: from the first token through the
	// last argument, or through the matching end for a block header.
	loc SourceLocation
	// header is the span of the command words, excluding the trailing do
	// and background markers.
	header SourceLocation
	// open and close are the block delimiters; invalid for an ordinary
	// statement.
	open       SourceLocation
	close      SourceLocation
	want       Expectation // the outcome the statement asks for
	line       int         // one-based line number
	background bool        // command should run in background (ends with a trailing &)
	opensBlock bool        // the header of a block: the body follows through `end`
}

const argSepChars = " \t\r\n#"

// parseStmt parses a single line as a list of space-separated arguments,
// subject to environment variable expansion (but not resplitting).
// Single quotes around text disable splitting and expansion.
// To embed a single quote, double it:
//
//	'Don''t communicate by sharing memory.'
//
// parseStmt does not resolve the command name and never mutates its result.
// offset is the zero-based byte offset of the line in the script, so every
// recorded location names the original source. A bare `end` returns the
// statement carrying the delimiter's location together with [errEndBlock].
func parseStmt(filename string, lineno, offset int, line string) (st *stmt, err error) {
	st = &stmt{file: filename, line: lineno, text: line}
	at := func(from, to int) SourceLocation {
		return SourceLocation{
			File:  filename,
			Start: SourcePosition{Line: lineno, Column: from + 1, Offset: offset + from},
			End:   SourcePosition{Line: lineno, Column: to + 1, Offset: offset + to},
		}
	}
	// mark grows the statement's span to cover one more token.
	mark := func(span SourceLocation) {
		if !st.loc.Valid() {
			st.loc.File = span.File
			st.loc.Start = span.Start
		}
		st.loc.End = span.End
	}
	// prefixExpectation reads the expectation a bare first word declares:
	// the '!' or '?' prefix, or the default for any other word.
	prefixExpectation := func(arg string) Expectation {
		switch arg {
		case "!":
			return ExpectFailure
		case "?":
			return ExpectEither
		default:
			return ExpectSuccess
		}
	}
	var (
		rawArg []Fragment // text fragments of current arg so far (need to add line[start:i])
		start  = -1       // if >= 0, position where current arg text chunk starts
		quoted = false    // currently processing quoted text
		// tokStart and tokEnd delimit the written span of the token being
		// read, including its quotes: fragments alone miss them.
		tokStart = -1
		tokEnd   = -1
		nameLoc  SourceLocation
	)

	flushArg := func() error {
		if len(rawArg) == 0 {
			return nil // Nothing to flush.
		}
		defer func() {
			rawArg = nil
			tokStart, tokEnd = -1, -1
		}()

		span := at(tokStart, tokEnd)

		if st.name == "" && len(rawArg) == 1 && !rawArg[0].Quoted {
			arg := rawArg[0].Text

			// Command prefix ! means negate the expectations about this command:
			// go command should fail, match should not be found, etc.
			// Prefix ? means allow either success or failure.
			switch want := prefixExpectation(arg); want {
			case ExpectFailure, ExpectEither:
				if st.want != ExpectSuccess {
					return errDuplicatedPrefix
				}
				st.want = want
				mark(span)
				return nil
			}

			// Command prefix [cond] means only run this command if cond is
			// satisfied.
			if strings.HasPrefix(arg, "[") && strings.HasSuffix(arg, "]") {
				negated := false
				inner := strings.TrimSpace(arg[1 : len(arg)-1])
				if strings.HasPrefix(inner, "!") {
					negated = true
					inner = strings.TrimSpace(inner[1:])
				}
				if inner == "" {
					return errEmptyCondition
				}
				st.conds = append(st.conds, CondGuard{Location: span, Tag: inner, Negated: negated})
				mark(span)
				return nil
			}

			if arg == "" {
				return errEmptyCommand
			}
			st.name = arg
			nameLoc = span
			mark(span)
			return nil
		}

		st.args = append(st.args, Arg(rawArg))
		st.argLocs = append(st.argLocs, span)
		mark(span)
		return nil
	}

	for i := 0; ; i++ {
		if !quoted && (i >= len(line) || strings.ContainsRune(argSepChars, rune(line[i]))) {
			// Found arg-separating space.
			if start >= 0 {
				rawArg = append(rawArg, Fragment{Text: line[start:i], Location: at(start, i)})
				start = -1
			}
			if err := flushArg(); err != nil {
				return nil, err
			}
			if i >= len(line) || line[i] == '#' {
				break
			}
			continue
		}
		if i >= len(line) {
			return nil, errUnterminatedQuote
		}
		if line[i] == '\'' {
			if tokStart < 0 {
				tokStart = i
			}
			tokEnd = i + 1
			if !quoted {
				// starting a quoted chunk
				if start >= 0 {
					rawArg = append(rawArg, Fragment{Text: line[start:i], Location: at(start, i)})
				}
				start = i + 1
				quoted = true
				continue
			}
			// 'foo''bar' means foo'bar, like in rc shell and Pascal.
			if i+1 < len(line) && line[i+1] == '\'' {
				rawArg = append(rawArg, Fragment{Text: line[start:i], Quoted: true, Location: at(start, i)})
				start = i + 1
				tokEnd = i + 2
				i++ // skip over second ' before next iteration
				continue
			}
			// ending a quoted chunk
			rawArg = append(rawArg, Fragment{Text: line[start:i], Quoted: true, Location: at(start, i)})
			start = i + 1
			quoted = false
			continue
		}
		// found character worth saving; make sure we're saving
		if tokStart < 0 {
			tokStart = i
		}
		tokEnd = i + 1
		if start < 0 {
			start = i
		}
	}

	if st.name == "" {
		if st.want != ExpectSuccess || len(st.conds) > 0 || len(st.args) > 0 || st.background {
			// The line contains a command prefix or suffix, but no actual command.
			return nil, errMissingCommand
		}

		// The line is blank, or contains only a comment.
		return nil, nil
	}

	if st.name == "end" {
		// A bare `end` closes the innermost open block; anything else
		// around `end` is malformed.
		if len(st.args) > 0 || st.want != ExpectSuccess || len(st.conds) > 0 || st.background || st.opensBlock {
			return nil, errStr("unexpected tokens around 'end'")
		}
		st.header = st.loc
		return st, errEndBlock
	}

	// Trailing markers strip from the end, at most one of each, in either
	// order (`worker &first do`): a `do` that becomes trailing after the
	// background marker still opens the block. The whole statement's span
	// keeps the stripped markers: it covers the statement as written.
	sawDo, sawBackground := false, false
	var markerEnd SourcePosition
	for n := len(st.args); n > 0; n = len(st.args) {
		last := st.args[n-1]
		if !sawDo && len(last) == 1 && !last[0].Quoted && last[0].Text == "do" {
			// A trailing unquoted `do` opens a block: the body follows
			// through the matching `end`. A quoted 'do' stays an ordinary
			// argument, and a `do` that is not trailing does too.
			sawDo = true
			st.opensBlock = true
			st.open = last.Location()
			if end := last.Location().End; !markerEnd.Valid() || end.Offset > markerEnd.Offset {
				markerEnd = end
			}
			st.args = st.args[:n-1]
			continue
		}
		if !sawBackground && len(last) == 1 && !last[0].Quoted && strings.HasPrefix(last[0].Text, "&") {
			// Only `&` (anonymous) or `&` plus a valid operation name is
			// the background marker: any other trailing &-token, such as
			// `echo a &&` or `echo a &1x`, stays an ordinary argument.
			name := last[0].Text[1:]
			if name == "" || validOperationName(name) {
				sawBackground = true
				st.background = true
				if name != "" {
					st.opName = name
				}
				if end := last.Location().End; !markerEnd.Valid() || end.Offset > markerEnd.Offset {
					markerEnd = end
				}
				st.args = st.args[:n-1]
				continue
			}
		}
		break
	}

	// The stripped markers' spans leave argLocs with the surviving
	// arguments only: ArgLocation pairs with Args.
	if n := len(st.argLocs) - len(st.args); n > 0 {
		st.argLocs = st.argLocs[:len(st.argLocs)-n]
	}

	// The header spans the command words: everything the statement wrote
	// except the trailing block and background markers. The whole
	// statement's span keeps them, and for a block header parseHeader
	// extends it past the matching `end`.
	st.header = st.loc
	if n := len(st.args); n > 0 {
		st.header.End = st.args[n-1].Location().End
	} else {
		st.header.End = nameLoc.End
	}
	st.loc.End = st.header.End
	if markerEnd.Valid() && markerEnd.Offset > st.loc.End.Offset {
		st.loc.End = markerEnd
	}
	return st, nil
}

// Errors reported by parseStmt. They carry no location: callers add one.
var (
	errDuplicatedPrefix  = errStr("duplicated '!' or '?' token")
	errEmptyCondition    = errStr("empty condition")
	errEmptyCommand      = errStr("empty command")
	errUnterminatedQuote = errStr("unterminated quoted argument")
	errMissingCommand    = errStr("missing command")
	errEndBlock          = errStr("unexpected end")
)

type errStr string

func (e errStr) Error() string { return string(e) }

// A Block is the parsed body of a block command: an immutable sequence of
// statements with source locations. It can be executed any number of times —
// each execution resolves commands and expands arguments anew, against what
// is current at that time — and forwarded to other commands through
// [Call.Block]. Blocks are created by parsing; there is no way to build one
// programmatically.
type Block struct {
	stmts []*stmt
}

// Empty reports whether the block holds no statements. A nil Block is empty;
// it is distinct from a supplied but empty block, which a handler observes
// as a non-nil Block that reports Empty.
func (b *Block) Empty() bool {
	return b == nil || len(b.stmts) == 0
}

// Len returns the number of statements in the block. A nil block has none.
func (b *Block) Len() int {
	if b == nil {
		return 0
	}
	return len(b.stmts)
}

// At returns the block's statement at index i. An index outside the block
// panics, like a slice index.
func (b *Block) At(i int) Statement {
	if b == nil || i < 0 || i >= len(b.stmts) {
		panic(fmt.Sprintf("testscript: block statement index %d out of range for %d statements", i, b.Len()))
	}
	return Statement{stmt: b.stmts[i]}
}

// Statements returns the block's statements in source order. The statements
// are immutable views of the parser's representation; iterating a block
// never executes or modifies it.
func (b *Block) Statements() iter.Seq[Statement] {
	return func(yield func(Statement) bool) {
		if b == nil {
			return
		}
		for _, st := range b.stmts {
			if !yield(Statement{stmt: st}) {
				return
			}
		}
	}
}

// Slice returns a block holding the statements in the half-open range
// [start, end), in their original order and with their original source
// locations. The selected block shares the immutable statements with the
// original: slicing neither copies nor mutates them, and executing a slice
// never affects the original block. An empty range is a valid empty block.
// A range outside the block panics, like a slice expression; a nil block
// slices like an empty one, so only its [0, 0) range is valid.
func (b *Block) Slice(start, end int) *Block {
	n := b.Len()
	if start < 0 || end < start || end > n {
		panic(fmt.Sprintf("testscript: block slice [%d:%d] out of range for %d statements", start, end, n))
	}
	stmts := make([]*stmt, end-start)
	if b != nil {
		copy(stmts, b.stmts[start:end])
	}
	return &Block{stmts: stmts}
}

// Location returns the span covering the block's statements, from the first
// statement's start to the last statement's end. The delimiters are not
// part of the span: a block header statement reports them through
// [Statement.OpenLocation] and [Statement.CloseLocation]. An empty or nil
// block reports an invalid location.
func (b *Block) Location() SourceLocation {
	var loc SourceLocation
	for st := range b.Statements() {
		sl := st.Location()
		if !sl.Valid() {
			continue
		}
		if !loc.Valid() {
			loc.File = sl.File
			loc.Start = sl.Start
		}
		loc.End = sl.End
	}
	return loc
}

// maxBlockDepth bounds how deeply block headers may nest when parsing,
// preventing runaway recursion. It is deliberately generous relative to
// execution: each block level costs two dispatcher frames, so a block near
// this depth fails at the invocation depth limit long before parsing would.
const maxBlockDepth = maxInvokeDepth

// A blockParser reads a block body from the script. Lines are read in order
// and parsed exactly once; nested blocks recurse through parseBody, bounded
// by maxBlockDepth.
type blockParser struct {
	script     *bufio.Reader
	file       string
	lineno     int
	headerLine int // the line of the block header whose body is being read
	offset     int // the byte offset the next read line starts at
}

// parseHeader reads the body of a block header through its matching `end`
// and attaches it to the header, together with the delimiter locations and
// the whole statement's span.
func (p *blockParser) parseHeader(header *stmt) error {
	stmts, close, err := p.parseBody(0)
	if err != nil {
		return err
	}
	header.body = &Block{stmts: stmts}
	header.close = close
	header.loc.End = close.End
	return nil
}

// parseBody parses statements through the body's matching `end`, whose
// location it returns.
func (p *blockParser) parseBody(depth int) ([]*stmt, SourceLocation, error) {
	var body []*stmt
	for {
		line, err := p.script.ReadString('\n')
		if err == io.EOF && line == "" {
			return nil, SourceLocation{}, errStr(
				fmt.Sprintf("missing end for block opened at %s:%d", p.file, p.headerLine),
			)
		}
		if err != nil && err != io.EOF {
			return nil, SourceLocation{}, err
		}
		lineOffset := p.offset
		p.offset += len(line)
		line = strings.TrimSuffix(line, "\n")
		p.lineno++
		st, perr := parseStmt(p.file, p.lineno, lineOffset, line)
		if perr == errEndBlock {
			return body, st.header, nil
		}
		if perr != nil {
			return nil, SourceLocation{}, perr
		}
		if st == nil {
			continue // blank line or comment
		}
		if st.opensBlock {
			if depth >= maxBlockDepth {
				return nil, SourceLocation{}, errStr("blocks nested too deeply")
			}
			nested, close, err := p.parseBody(depth + 1)
			if err != nil {
				return nil, SourceLocation{}, err
			}
			st.body = &Block{stmts: nested}
			st.close = close
			st.loc.End = close.End
		}
		body = append(body, st)
	}
}

// expandArgs expands the shell variables in args and joins their fragments to
// form the final arguments to pass to a command.
func expandArgs(s *State, args []Arg, regexpArgs []int) []string {
	expanded := make([]string, 0, len(args))
	for i, arg := range args {
		isRegexp := false
		for _, j := range regexpArgs {
			if i == j {
				isRegexp = true
				break
			}
		}

		var b strings.Builder
		for _, frag := range arg {
			if frag.Quoted {
				b.WriteString(frag.Text)
			} else {
				b.WriteString(s.ExpandEnv(frag.Text, isRegexp))
			}
		}
		expanded = append(expanded, b.String())
	}
	return expanded
}

// quoteArgs returns a string that parseStmt would parse as args when passed
// to a command.
//
// TODO(bcmills): This function should have a fuzz test.
func quoteArgs(args []string) string {
	var b strings.Builder
	for i, arg := range args {
		if i > 0 {
			b.WriteString(" ")
		}
		if strings.ContainsAny(arg, "'"+argSepChars) {
			// Quote the argument to a form that would be parsed as a single argument.
			b.WriteString("'")
			b.WriteString(strings.ReplaceAll(arg, "'", "''"))
			b.WriteString("'")
		} else {
			b.WriteString(arg)
		}
	}
	return b.String()
}
