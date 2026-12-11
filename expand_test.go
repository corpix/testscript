// Characterization tests for argument expansion.

package testscript

import (
	"context"
	"os"
	"reflect"
	"testing"
)

func TestExpandArgs(t *testing.T) {
	s, err := NewState(context.Background(), t.TempDir(), []string{"A=init", "B=beta", "DOTTY=a.c"})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		args       []Arg
		regexpArgs []int
		want       []string
	}{
		{
			name: "simple",
			args: []Arg{{{Text: "$A"}}},
			want: []string{"init"},
		},
		{
			name: "braced and combined",
			args: []Arg{{{Text: "${A}-${B}"}}},
			want: []string{"init-beta"},
		},
		{
			name: "unset expands to empty",
			args: []Arg{{{Text: "$UNSET"}}},
			want: []string{""},
		},
		{
			name: "quoted fragments are not expanded",
			args: []Arg{{{Text: "$A", Quoted: true}}},
			want: []string{"$A"},
		},
		{
			name: "mixed fragments within one argument",
			args: []Arg{{{Text: "a"}, {Text: "$B", Quoted: true}, {Text: "c"}}},
			want: []string{"a$Bc"},
		},
		{
			name: "path and list separators",
			args: []Arg{{{Text: "${/}${:}"}}},
			want: []string{string(os.PathSeparator) + string(os.PathListSeparator)},
		},
		{
			name:       "regexp arguments are quoted when expanded",
			args:       []Arg{{{Text: "$DOTTY"}}},
			regexpArgs: []int{0},
			want:       []string{`a\.c`},
		},
		{
			name: "non-regexp arguments expand unquoted",
			args: []Arg{{{Text: "$DOTTY"}}},
			want: []string{"a.c"},
		},
		{
			name:       "literal regexp text is left alone",
			args:       []Arg{{{Text: "a.c"}}},
			regexpArgs: []int{0},
			want:       []string{"a.c"},
		},
	}

	for _, tt := range tests {
		got := expandArgs(s, tt.args, tt.regexpArgs)
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: expandArgs = %q; want %q", tt.name, got, tt.want)
		}
	}
}

// TestExpandArgsDeferred pins that expansion happens against the environment
// current at execution time, not at parse time: the same raw arguments expand
// differently after the environment changes.
func TestExpandArgsDeferred(t *testing.T) {
	s, err := NewState(context.Background(), t.TempDir(), []string{"A=first"})
	if err != nil {
		t.Fatal(err)
	}
	args := []Arg{{{Text: "$A"}}}

	if got := expandArgs(s, args, nil); !reflect.DeepEqual(got, []string{"first"}) {
		t.Fatalf("first expansion = %q; want [first]", got)
	}
	if err := s.Setenv("A", "second"); err != nil {
		t.Fatal(err)
	}
	if got := expandArgs(s, args, nil); !reflect.DeepEqual(got, []string{"second"}) {
		t.Fatalf("second expansion = %q; want [second]", got)
	}
}

// TestArgText pins the unexpanded text view used for RegexpArgs.
func TestArgText(t *testing.T) {
	arg := Arg{{Text: "pre"}, {Text: "$V", Quoted: true}, {Text: "post"}}
	if got, want := arg.text(), "pre$Vpost"; got != want {
		t.Errorf("text = %q; want %q", got, want)
	}
	if got, want := argTexts([]Arg{arg, Literal("x")}), []string{"pre$Vpost", "x"}; !reflect.DeepEqual(got, want) {
		t.Errorf("argTexts = %q; want %q", got, want)
	}
}
