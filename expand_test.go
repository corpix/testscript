// Characterization tests for argument expansion.

package script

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
		rawArgs    [][]argFragment
		regexpArgs []int
		want       []string
	}{
		{
			name:    "simple",
			rawArgs: [][]argFragment{{{s: "$A"}}},
			want:    []string{"init"},
		},
		{
			name:    "braced and combined",
			rawArgs: [][]argFragment{{{s: "${A}-${B}"}}},
			want:    []string{"init-beta"},
		},
		{
			name:    "unset expands to empty",
			rawArgs: [][]argFragment{{{s: "$UNSET"}}},
			want:    []string{""},
		},
		{
			name:    "quoted fragments are not expanded",
			rawArgs: [][]argFragment{{{s: "$A", quoted: true}}},
			want:    []string{"$A"},
		},
		{
			name:    "mixed fragments within one argument",
			rawArgs: [][]argFragment{{{s: "a"}, {s: "$B", quoted: true}, {s: "c"}}},
			want:    []string{"a$Bc"},
		},
		{
			name:    "path and list separators",
			rawArgs: [][]argFragment{{{s: "${/}${:}"}}},
			want:    []string{string(os.PathSeparator) + string(os.PathListSeparator)},
		},
		{
			name:       "regexp arguments are quoted when expanded",
			rawArgs:    [][]argFragment{{{s: "$DOTTY"}}},
			regexpArgs: []int{0},
			want:       []string{`a\.c`},
		},
		{
			name:    "non-regexp arguments expand unquoted",
			rawArgs: [][]argFragment{{{s: "$DOTTY"}}},
			want:    []string{"a.c"},
		},
		{
			name:       "literal regexp text is left alone",
			rawArgs:    [][]argFragment{{{s: "a.c"}}},
			regexpArgs: []int{0},
			want:       []string{"a.c"},
		},
	}

	for _, tt := range tests {
		got := expandArgs(s, tt.rawArgs, tt.regexpArgs)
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
	rawArgs := [][]argFragment{{{s: "$A"}}}

	if got := expandArgs(s, rawArgs, nil); !reflect.DeepEqual(got, []string{"first"}) {
		t.Fatalf("first expansion = %q; want [first]", got)
	}
	if err := s.Setenv("A", "second"); err != nil {
		t.Fatal(err)
	}
	if got := expandArgs(s, rawArgs, nil); !reflect.DeepEqual(got, []string{"second"}) {
		t.Fatalf("second expansion = %q; want [second]", got)
	}
}
