// Characterization tests for the statement parser.
//
// These tests pin the current parse behavior. When a correction lands, the
// corresponding expectation is updated in the same commit.

package testscript

import (
	"bufio"
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	// span is the location a token occupies on line 1 at offset 0.
	span := func(from, to int) SourceLocation {
		return SourceLocation{
			File:  "testscript.txt",
			Start: SourcePosition{Line: 1, Column: from + 1, Offset: from},
			End:   SourcePosition{Line: 1, Column: to + 1, Offset: to},
		}
	}
	tests := []struct {
		line string
		want *stmt
	}{
		{line: "echo hello world", want: &stmt{
			name:    "echo",
			args:    []Arg{{{Text: "hello", Location: span(5, 10)}}, {{Text: "world", Location: span(11, 16)}}},
			argLocs: []SourceLocation{span(5, 10), span(11, 16)},
			loc:     span(0, 16), header: span(0, 16),
		}},
		{line: "echo 'hello  world'", want: &stmt{
			name: "echo",
			// an argument ending in a quoted chunk is closed by an empty
			// unquoted fragment
			args: []Arg{
				{{Text: "hello  world", Quoted: true, Location: span(6, 18)}, {Text: "", Location: span(19, 19)}},
			},
			argLocs: []SourceLocation{span(5, 19)},
			loc:     span(0, 19),
			header:  span(0, 19),
		}},
		{line: `echo 'Don''t'`, want: &stmt{
			// the escaped quote lands at the start of the following fragment
			name: "echo",
			args: []Arg{
				{
					{Text: "Don", Quoted: true, Location: span(6, 9)},
					{Text: "'t", Quoted: true, Location: span(10, 12)},
					{Text: "", Location: span(13, 13)},
				},
			},
			argLocs: []SourceLocation{span(5, 13)},
			loc:     span(0, 13),
			header:  span(0, 13),
		}},
		{line: `echo pre'$V'post`, want: &stmt{
			// an argument ending unquoted gets no trailing fragment
			name: "echo",
			args: []Arg{
				{
					{Text: "pre", Location: span(5, 8)},
					{Text: "$V", Quoted: true, Location: span(9, 11)},
					{Text: "post", Location: span(12, 16)},
				},
			},
			argLocs: []SourceLocation{span(5, 16)},
			loc:     span(0, 16),
			header:  span(0, 16),
		}},
		{line: "! echo x", want: &stmt{
			want:    ExpectFailure,
			name:    "echo",
			args:    []Arg{{{Text: "x", Location: span(7, 8)}}},
			argLocs: []SourceLocation{span(7, 8)},
			loc:     span(0, 8), header: span(0, 8),
		}},
		{line: "? echo x", want: &stmt{
			want:    ExpectEither,
			name:    "echo",
			args:    []Arg{{{Text: "x", Location: span(7, 8)}}},
			argLocs: []SourceLocation{span(7, 8)},
			loc:     span(0, 8), header: span(0, 8),
		}},
		{line: "[root] [!GOOS:plan9] echo x", want: &stmt{
			conds: []CondGuard{
				{Location: span(0, 6), Tag: "root"},
				{Location: span(7, 20), Tag: "GOOS:plan9", Negated: true},
			},
			name:    "echo",
			args:    []Arg{{{Text: "x", Location: span(26, 27)}}},
			argLocs: []SourceLocation{span(26, 27)},
			loc:     span(0, 27), header: span(0, 27),
		}},
		{line: "echo x &", want: &stmt{
			name:       "echo",
			args:       []Arg{{{Text: "x", Location: span(5, 6)}}},
			argLocs:    []SourceLocation{span(5, 6)},
			background: true,
			loc:        span(0, 8), header: span(0, 6),
		}},
		{line: "echo '&' x &", want: &stmt{
			name: "echo",
			args: []Arg{
				{{Text: "&", Quoted: true, Location: span(6, 7)}, {Text: "", Location: span(8, 8)}},
				{{Text: "x", Location: span(9, 10)}},
			},
			argLocs:    []SourceLocation{span(5, 8), span(9, 10)},
			background: true,
			loc:        span(0, 12),
			header:     span(0, 10),
		}},
		{line: "cmd & &", want: &stmt{
			name:       "cmd",
			args:       []Arg{{{Text: "&", Location: span(4, 5)}}},
			argLocs:    []SourceLocation{span(4, 5)},
			background: true,
			loc:        span(0, 7), header: span(0, 5),
		}},
		{line: "worker do &first", want: &stmt{
			name:       "worker",
			args:       []Arg{},
			argLocs:    []SourceLocation{},
			background: true,
			opName:     "first",
			opensBlock: true,
			open:       span(7, 9),
			loc:        span(0, 16), header: span(0, 6),
		}},
		{line: "echo\ttabbed", want: &stmt{
			name:    "echo",
			args:    []Arg{{{Text: "tabbed", Location: span(5, 11)}}},
			argLocs: []SourceLocation{span(5, 11)},
			loc:     span(0, 11), header: span(0, 11),
		}},
		{line: "echo x # trailing comment", want: &stmt{
			name:    "echo",
			args:    []Arg{{{Text: "x", Location: span(5, 6)}}},
			argLocs: []SourceLocation{span(5, 6)},
			loc:     span(0, 6), header: span(0, 6),
		}},
		{line: "?cmd", want: &stmt{
			// prefixes are only recognized when separated from the command name
			name: "?cmd",
			loc:  span(0, 4), header: span(0, 4),
		}},
	}

	for _, tt := range tests {
		cmd, err := parseStmt("testscript.txt", 1, 0, tt.line)
		if err != nil {
			t.Errorf("parseStmt(%q): unexpected error %v", tt.line, err)
			continue
		}
		tt.want.file = "testscript.txt"
		tt.want.line = 1
		tt.want.text = tt.line
		if !reflect.DeepEqual(cmd, tt.want) {
			t.Errorf("parseStmt(%q):\n got %+v\nwant %+v", tt.line, cmd, tt.want)
		}
	}
}

func TestParseBlankLines(t *testing.T) {
	for _, line := range []string{"", "   ", "\t", "# a comment", "   # indented comment"} {
		cmd, err := parseStmt("testscript.txt", 1, 0, line)
		if cmd != nil || err != nil {
			t.Errorf("parseStmt(%q) = (%+v, %v); want (nil, nil)", line, cmd, err)
		}
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		line    string
		wantErr string
	}{
		{line: "! ? echo", wantErr: "duplicated '!' or '?' token"},
		{line: "? ! echo", wantErr: "duplicated '!' or '?' token"},
		{line: "[] echo", wantErr: "empty condition"},
		{line: "[!] echo", wantErr: "empty condition"},
		{line: "'unterminated", wantErr: "unterminated quoted argument"},
		{line: "!", wantErr: "missing command"},
		{line: "[root]", wantErr: "missing command"},
		{line: "! [cond]", wantErr: "missing command"},
		// '&' as the first word is an ordinary command name, not a marker
		{line: "&", wantErr: ""},
		// a quoted "[ ]" is an ordinary argument, not a condition prefix
		{line: "'[ ]' echo", wantErr: ""},
	}

	for _, tt := range tests {
		cmd, err := parseStmt("testscript.txt", 7, 0, tt.line)
		if tt.wantErr == "" {
			if err != nil {
				t.Errorf("parseStmt(%q): unexpected error %v", tt.line, err)
			}
			continue
		}
		if err == nil || err.Error() != tt.wantErr {
			t.Errorf("parseStmt(%q) error = %v; want %q", tt.line, err, tt.wantErr)
		}
		if cmd != nil {
			t.Errorf("parseStmt(%q) = %+v; want nil command on error", tt.line, cmd)
		}
	}
}

// TestStmtExecutableRepeatedly pins the immutability contract of parsed
// statements: parsing the same line twice yields equal statements, and
// expanding one of them (twice, under different environments) does not change
// either.
func TestStmtExecutableRepeatedly(t *testing.T) {
	s, err := NewState(context.Background(), t.TempDir(), []string{"A=first"})
	if err != nil {
		t.Fatal(err)
	}
	line := "! [GOOS:plan9] echo $A 'x  y' &"
	first, err := parseStmt("testscript.txt", 1, 0, line)
	if err != nil {
		t.Fatal(err)
	}
	second, err := parseStmt("testscript.txt", 1, 0, line)
	if err != nil {
		t.Fatal(err)
	}

	if got := expandArgs(s, first.args, nil); !reflect.DeepEqual(got, []string{"first", "x  y"}) {
		t.Fatalf("first expansion = %q", got)
	}
	if err := s.Setenv("A", "second"); err != nil {
		t.Fatal(err)
	}
	if got := expandArgs(s, first.args, nil); !reflect.DeepEqual(got, []string{"second", "x  y"}) {
		t.Fatalf("second expansion = %q", got)
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("executing a statement mutated it:\n got %+v\nwant %+v", first, second)
	}
}

// FuzzQuoteParseRoundTrip checks that quoteArgs produces lines that parse back
// into the same arguments.
//
// Known lossiness, skipped rather than failed: empty arguments vanish,
// arguments containing '$' are subject to expansion on re-expansion, and a
// lone trailing "&" is consumed as the background marker.
func FuzzQuoteParseRoundTrip(f *testing.F) {
	f.Add("hello", "world")
	f.Add("hello world", "don't")
	f.Add("#hash", "&amp")
	f.Add("a.b", "c'd")
	f.Add("éè", "中")
	f.Add("a&b", "x")

	f.Fuzz(func(t *testing.T, a, b string) {
		args := []string{a, b}
		for _, arg := range args {
			switch arg {
			case "":
				t.Skip("quoteArgs cannot represent empty arguments")
			case "&":
				t.Skip("a trailing '&' argument would be consumed as the background marker")
			case "do":
				t.Skip("a trailing 'do' argument would be consumed as the block marker")
			}
			if strings.HasPrefix(arg, "&") {
				t.Skip("a trailing '&name' argument would be consumed as the background marker")
			}
			if strings.Contains(arg, "$") {
				t.Skip("expansion is not idempotent")
			}
		}

		line := "echo " + quoteArgs(args)
		cmd, err := parseStmt("fuzz.txt", 1, 0, line)
		if err != nil {
			t.Fatalf("parseStmt(%q): %v", line, err)
		}
		if cmd.background {
			t.Fatalf("parseStmt(%q): trailing '&' misdetected", line)
		}
		got := argTexts(cmd.args)
		if !reflect.DeepEqual(got, args) {
			t.Fatalf("round-trip of %q: parseStmt(%q) yielded %q", args, line, got)
		}
	})
}

// parseBlockLines parses lines as the body of a block header, mirroring the
// engine's read-ahead.
func parseBlockLines(t *testing.T, file string, headerLine int, lines []string) ([]*stmt, error) {
	t.Helper()
	p := &blockParser{
		file:       file,
		script:     bufio.NewReader(strings.NewReader(strings.Join(lines, "\n") + "\n")),
		lineno:     headerLine,
		headerLine: headerLine,
	}
	stmts, _, err := p.parseBody(0)
	return stmts, err
}

// TestParseBlock pins the block syntax: the trailing unquoted `do` opens a
// block, the matching bare `end` closes it, nesting recurses, quoting
// protects `do` and `end`, and errors name the offending line.
func TestParseBlock(t *testing.T) {
	t.Run("simple", func(t *testing.T) {
		stmts, err := parseBlockLines(t, "testscript.txt", 1, []string{"inspect", "verify", "end"})
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if len(stmts) != 2 || stmts[0].name != "inspect" || stmts[1].name != "verify" {
			t.Fatalf("stmts = %v", stmts)
		}
	})

	t.Run("nested", func(t *testing.T) {
		stmts, err := parseBlockLines(t, "testscript.txt", 1, []string{"inner do", "act", "end", "after", "end"})
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if len(stmts) != 2 {
			t.Fatalf("stmts = %d; want the nested block plus the statement after the end", len(stmts))
		}
		inner := stmts[0]
		if !inner.opensBlock || inner.body == nil || len(inner.body.stmts) != 1 || inner.body.stmts[0].name != "act" {
			t.Fatalf("inner = %v; want one body statement", inner)
		}
		if inner.body.stmts[0].line != 3 {
			t.Errorf("body statement line = %d; want 3", inner.body.stmts[0].line)
		}
		if stmts[1].name != "after" || stmts[1].line != 5 {
			t.Errorf("after = %v; want it on line 5, after the consumed end", stmts[1])
		}
	})

	t.Run("empty", func(t *testing.T) {
		stmts, err := parseBlockLines(t, "testscript.txt", 1, []string{"end"})
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if len(stmts) != 0 {
			t.Fatalf("stmts = %d; want an empty body", len(stmts))
		}
	})

	t.Run("header markers before do", func(t *testing.T) {
		st, err := parseStmt("testscript.txt", 1, 0, "worker &first do")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if !st.background || st.opName != "first" || !st.opensBlock {
			t.Fatalf("st = %v; want the background marker and the block header", st)
		}
	})

	t.Run("quoting protects the delimiters", func(t *testing.T) {
		stmts, err := parseBlockLines(t, "testscript.txt", 1, []string{"echo 'end'", "echo 'do'", "end"})
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if len(stmts) != 2 {
			t.Fatalf("stmts = %d; want both lines as ordinary statements", len(stmts))
		}
	})

	t.Run("mid-line do stays an argument", func(t *testing.T) {
		stmts, err := parseBlockLines(t, "testscript.txt", 1, []string{"echo do bar", "end"})
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if len(stmts) != 1 || stmts[0].opensBlock {
			t.Fatalf("stmts = %v; want an ordinary statement", stmts)
		}
	})

	t.Run("missing end", func(t *testing.T) {
		_, err := parseBlockLines(t, "testscript.txt", 1, []string{"act"})
		if err == nil || !strings.Contains(err.Error(), "missing end for block opened at testscript.txt:1") {
			t.Fatalf("err = %v; want the missing end named", err)
		}
	})

	t.Run("unexpected end in a nested body", func(t *testing.T) {
		// A bare end closes the innermost block; the outer one then misses
		// its own.
		_, err := parseBlockLines(t, "testscript.txt", 1, []string{"inner do", "end"})
		if err == nil || !strings.Contains(err.Error(), "missing end") {
			t.Fatalf("err = %v; want the outer block's missing end", err)
		}
	})

	t.Run("tokens around end", func(t *testing.T) {
		for _, line := range []string{"end extra", "! end", "end do"} {
			if _, err := parseBlockLines(t, "testscript.txt", 1, []string{line}); err == nil {
				t.Errorf("parseBlockLines(%q) = nil; want the malformed end rejected", line)
			}
		}
	})

	t.Run("blank lines and comments are skipped", func(t *testing.T) {
		stmts, err := parseBlockLines(t, "testscript.txt", 1, []string{"", "# a comment", "act", "", "end"})
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if len(stmts) != 1 || stmts[0].name != "act" || stmts[0].line != 4 {
			t.Fatalf("stmts = %v; want act on line 4", stmts)
		}
	})

	t.Run("nesting is bounded", func(t *testing.T) {
		var lines []string
		for i := 0; i <= maxBlockDepth; i++ {
			lines = append(lines, "noop do")
		}
		for i := 0; i <= maxBlockDepth; i++ {
			lines = append(lines, "end")
		}
		if _, err := parseBlockLines(t, "testscript.txt", 1, lines); err == nil {
			t.Fatal("parse = nil; want the nesting bound reported")
		}
	})
}

// TestParseStmtEnd pins the top-level end forms: a bare end is the block
// closer (an unexpected statement outside a block), anything around it is
// malformed.
func TestParseStmtEnd(t *testing.T) {
	if _, err := parseStmt("testscript.txt", 1, 0, "end"); err != errEndBlock {
		t.Errorf("parseStmt(end) = %v; want errEndBlock", err)
	}
	if _, err := parseStmt("testscript.txt", 1, 0, "end extra"); err == nil || err == errEndBlock {
		t.Errorf("parseStmt(end extra) = %v; want a malformed-end error", err)
	}
	if st, err := parseStmt("testscript.txt", 1, 0, "noop do"); err != nil || !st.opensBlock || st.text != "noop do" {
		t.Errorf("parseStmt(noop do) = %v, %v; want an opensBlock header carrying its text", st, err)
	}
}

// FuzzParseBlock pins that block parsing terminates without panicking on any
// input: recursion is bounded by maxBlockDepth and every line is parsed once.
func FuzzParseBlock(f *testing.F) {
	f.Add("noop do\nact\nend")
	f.Add("outer do\ninner do\nact\nend\nend")
	f.Add("noop do")
	f.Add("end")
	f.Add("noop do\nend\nend")
	f.Add("! [ok] worker &first do\nact\nend extra")
	f.Fuzz(func(t *testing.T, script string) {
		p := &blockParser{
			file:       "fuzz.txt",
			script:     bufio.NewReader(strings.NewReader(script + "\n")),
			lineno:     0,
			headerLine: 0,
		}
		_, _, _ = p.parseBody(0)
	})
}
