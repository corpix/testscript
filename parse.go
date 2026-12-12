// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package testscript

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

// A Fragment is one piece of an [Arg]: a run of text that was either written
// quoted (and is therefore never expanded) or unquoted.
type Fragment struct {
	Text   string
	Quoted bool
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

// text returns the unexpanded text of the argument.
func (arg Arg) text() string {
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
		texts[i] = arg.text()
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

// A stmt is a parsed statement: everything about one script line except the
// expanded form of its arguments.
//
// A stmt is immutable after parsing. It can be executed repeatedly, and its
// arguments are expanded anew for each execution against the environment
// current at that time.
type stmt struct {
	file       string
	line       int
	text       string // the source line, as written
	want       expectedStatus
	conds      []condition // all must be satisfied
	name       string      // the name of the command; must be non-empty
	args       []Arg       // arguments following name, unexpanded
	background bool        // command should run in background (ends with a trailing &)
	opName     string      // operation name from a trailing &name marker; empty for anonymous
	opensBlock bool        // the header of a block: the body follows through `end`
	body       *Block      // the block body, when the header opens one
}

// An expectedStatus describes the expected outcome of a command.
// Script execution halts when a command does not match its expected status.
type expectedStatus string

const (
	success          expectedStatus = ""
	failure          expectedStatus = "!"
	successOrFailure expectedStatus = "?"
)

type condition struct {
	want bool
	tag  string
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
func parseStmt(filename string, lineno int, line string) (st *stmt, err error) {
	st = &stmt{file: filename, line: lineno, text: line}
	var (
		rawArg []Fragment // text fragments of current arg so far (need to add line[start:i])
		start  = -1       // if >= 0, position where current arg text chunk starts
		quoted = false    // currently processing quoted text
	)

	flushArg := func() error {
		if len(rawArg) == 0 {
			return nil // Nothing to flush.
		}
		defer func() { rawArg = nil }()

		if st.name == "" && len(rawArg) == 1 && !rawArg[0].Quoted {
			arg := rawArg[0].Text

			// Command prefix ! means negate the expectations about this command:
			// go command should fail, match should not be found, etc.
			// Prefix ? means allow either success or failure.
			switch want := expectedStatus(arg); want {
			case failure, successOrFailure:
				if st.want != "" {
					return errDuplicatedPrefix
				}
				st.want = want
				return nil
			}

			// Command prefix [cond] means only run this command if cond is satisfied.
			if strings.HasPrefix(arg, "[") && strings.HasSuffix(arg, "]") {
				want := true
				arg = strings.TrimSpace(arg[1 : len(arg)-1])
				if strings.HasPrefix(arg, "!") {
					want = false
					arg = strings.TrimSpace(arg[1:])
				}
				if arg == "" {
					return errEmptyCondition
				}
				st.conds = append(st.conds, condition{want: want, tag: arg})
				return nil
			}

			if arg == "" {
				return errEmptyCommand
			}
			st.name = arg
			return nil
		}

		st.args = append(st.args, Arg(rawArg))
		return nil
	}

	for i := 0; ; i++ {
		if !quoted && (i >= len(line) || strings.ContainsRune(argSepChars, rune(line[i]))) {
			// Found arg-separating space.
			if start >= 0 {
				rawArg = append(rawArg, Fragment{Text: line[start:i]})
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
			if !quoted {
				// starting a quoted chunk
				if start >= 0 {
					rawArg = append(rawArg, Fragment{Text: line[start:i]})
				}
				start = i + 1
				quoted = true
				continue
			}
			// 'foo''bar' means foo'bar, like in rc shell and Pascal.
			if i+1 < len(line) && line[i+1] == '\'' {
				rawArg = append(rawArg, Fragment{Text: line[start:i], Quoted: true})
				start = i + 1
				i++ // skip over second ' before next iteration
				continue
			}
			// ending a quoted chunk
			rawArg = append(rawArg, Fragment{Text: line[start:i], Quoted: true})
			start = i + 1
			quoted = false
			continue
		}
		// found character worth saving; make sure we're saving
		if start < 0 {
			start = i
		}
	}

	if st.name == "" {
		if st.want != "" || len(st.conds) > 0 || len(st.args) > 0 || st.background {
			// The line contains a command prefix or suffix, but no actual command.
			return nil, errMissingCommand
		}

		// The line is blank, or contains only a comment.
		return nil, nil
	}

	// Trailing markers strip from the end, at most one of each, in either
	// order (`worker &first do`): a `do` that becomes trailing after the
	// background marker still opens the block.
	sawDo, sawBackground := false, false
	for n := len(st.args); n > 0; n = len(st.args) {
		last := st.args[n-1]
		if !sawDo && len(last) == 1 && !last[0].Quoted && last[0].Text == "do" {
			// A trailing unquoted `do` opens a block: the body follows
			// through the matching `end`. A quoted 'do' stays an ordinary
			// argument, and a `do` that is not trailing does too.
			sawDo = true
			st.opensBlock = true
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
				st.args = st.args[:n-1]
				continue
			}
		}
		break
	}

	if st.name == "end" {
		// A bare `end` closes the innermost open block; anything else
		// around `end` is malformed.
		if len(st.args) > 0 || st.want != "" || len(st.conds) > 0 || st.background || st.opensBlock {
			return nil, errStr("unexpected tokens around 'end'")
		}
		return nil, errEndBlock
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

// maxBlockDepth bounds how deeply block headers may nest when parsing,
// preventing runaway recursion. It is deliberately generous relative to
// execution: each block level costs two dispatcher frames, so a block near
// this depth fails at the invocation depth limit long before parsing would.
const maxBlockDepth = maxInvokeDepth

// A blockParser reads a block body from the script. Lines are read in order
// and parsed exactly once; nested blocks recurse through parseBody, bounded
// by maxBlockDepth.
type blockParser struct {
	file       string
	script     *bufio.Reader
	lineno     int
	headerLine int // the line of the block header whose body is being read
}

// parseHeader reads the body of a block header through its matching `end`
// and attaches it to the header.
func (p *blockParser) parseHeader(header *stmt) error {
	stmts, err := p.parseBody(0)
	if err != nil {
		return err
	}
	header.body = &Block{stmts: stmts}
	return nil
}

// parseBody parses statements through the body's matching `end`.
func (p *blockParser) parseBody(depth int) ([]*stmt, error) {
	var body []*stmt
	for {
		line, err := p.script.ReadString('\n')
		if err == io.EOF && line == "" {
			return nil, errStr(fmt.Sprintf("missing end for block opened at %s:%d", p.file, p.headerLine))
		}
		if err != nil && err != io.EOF {
			return nil, err
		}
		line = strings.TrimSuffix(line, "\n")
		p.lineno++
		st, perr := parseStmt(p.file, p.lineno, line)
		if perr == errEndBlock {
			return body, nil
		}
		if perr != nil {
			return nil, perr
		}
		if st == nil {
			continue // blank line or comment
		}
		if st.opensBlock {
			if depth >= maxBlockDepth {
				return nil, errStr("blocks nested too deeply")
			}
			nested, err := p.parseBody(depth + 1)
			if err != nil {
				return nil, err
			}
			st.body = &Block{stmts: nested}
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
