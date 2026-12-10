// Characterization tests for the statement parser.
//
// These tests pin the current parse behavior. When a correction lands, the
// corresponding expectation is updated in the same commit.

package script

import (
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		line string
		want *command
	}{
		{line: "echo hello world", want: &command{
			name:    "echo",
			rawArgs: [][]argFragment{{{s: "hello"}}, {{s: "world"}}},
		}},
		{line: "echo 'hello  world'", want: &command{
			name: "echo",
			// an argument ending in a quoted chunk is closed by an empty
			// unquoted fragment
			rawArgs: [][]argFragment{{{s: "hello  world", quoted: true}, {s: ""}}},
		}},
		{line: `echo 'Don''t'`, want: &command{
			// the escaped quote lands at the start of the following fragment
			name:    "echo",
			rawArgs: [][]argFragment{{{s: "Don", quoted: true}, {s: "'t", quoted: true}, {s: ""}}},
		}},
		{line: `echo pre'$V'post`, want: &command{
			// an argument ending unquoted gets no trailing fragment
			name:    "echo",
			rawArgs: [][]argFragment{{{s: "pre"}, {s: "$V", quoted: true}, {s: "post"}}},
		}},
		{line: "! echo x", want: &command{
			want:    failure,
			name:    "echo",
			rawArgs: [][]argFragment{{{s: "x"}}},
		}},
		{line: "? echo x", want: &command{
			want:    successOrFailure,
			name:    "echo",
			rawArgs: [][]argFragment{{{s: "x"}}},
		}},
		{line: "[root] [!GOOS:plan9] echo x", want: &command{
			conds:   []condition{{want: true, tag: "root"}, {want: false, tag: "GOOS:plan9"}},
			name:    "echo",
			rawArgs: [][]argFragment{{{s: "x"}}},
		}},
		{line: "echo x &", want: &command{
			name:       "echo",
			rawArgs:    [][]argFragment{{{s: "x"}}},
			background: true,
		}},
		{line: "echo '&' x &", want: &command{
			name:       "echo",
			rawArgs:    [][]argFragment{{{s: "&", quoted: true}, {s: ""}}, {{s: "x"}}},
			background: true,
		}},
		{line: "cmd & &", want: &command{
			name:       "cmd",
			rawArgs:    [][]argFragment{{{s: "&"}}},
			background: true,
		}},
		{line: "echo\ttabbed", want: &command{
			name:    "echo",
			rawArgs: [][]argFragment{{{s: "tabbed"}}},
		}},
		{line: "echo x # trailing comment", want: &command{
			name:    "echo",
			rawArgs: [][]argFragment{{{s: "x"}}},
		}},
		{line: "?cmd", want: &command{
			// prefixes are only recognized when separated from the command name
			name: "?cmd",
		}},
	}

	for _, tt := range tests {
		cmd, err := parse("script.txt", 1, tt.line)
		if err != nil {
			t.Errorf("parse(%q): unexpected error %v", tt.line, err)
			continue
		}
		tt.want.file = "script.txt"
		tt.want.line = 1
		if !reflect.DeepEqual(cmd, tt.want) {
			t.Errorf("parse(%q):\n got %+v\nwant %+v", tt.line, cmd, tt.want)
		}
	}
}

func TestParseBlankLines(t *testing.T) {
	for _, line := range []string{"", "   ", "\t", "# a comment", "   # indented comment"} {
		cmd, err := parse("script.txt", 1, line)
		if cmd != nil || err != nil {
			t.Errorf("parse(%q) = (%+v, %v); want (nil, nil)", line, cmd, err)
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
		cmd, err := parse("script.txt", 7, tt.line)
		if tt.wantErr == "" {
			if err != nil {
				t.Errorf("parse(%q): unexpected error %v", tt.line, err)
			}
			continue
		}
		if err == nil || err.Error() != tt.wantErr {
			t.Errorf("parse(%q) error = %v; want %q", tt.line, err, tt.wantErr)
		}
		if cmd != nil {
			t.Errorf("parse(%q) = %+v; want nil command on error", tt.line, cmd)
		}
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
			}
			if strings.Contains(arg, "$") {
				t.Skip("expansion is not idempotent")
			}
		}

		line := "echo " + quoteArgs(args)
		cmd, err := parse("fuzz.txt", 1, line)
		if err != nil {
			t.Fatalf("parse(%q): %v", line, err)
		}
		if cmd.background {
			t.Fatalf("parse(%q): trailing '&' misdetected", line)
		}
		got := make([]string, len(cmd.rawArgs))
		for i, frags := range cmd.rawArgs {
			var sb strings.Builder
			for _, frag := range frags {
				sb.WriteString(frag.s)
			}
			got[i] = sb.String()
		}
		if !reflect.DeepEqual(got, args) {
			t.Fatalf("round-trip of %q: parse(%q) yielded %q", args, line, got)
		}
	})
}
