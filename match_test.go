// Composition tests for the built-in match command: the three matching
// modes, structural validation, selection and execution semantics, output
// preservation, and composition with iter, with, and background operations —
// all through the public surface.

package testscript_test

import (
	"bufio"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"git.tatikoma.dev/corpix/testscript"
)

func TestMatchExactFirstMatch(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	h.run(t, `match ready do
    case starting pending do
        onearg starting-or-pending
    end
    case ready do
        onearg ready
    end
    case ready do
        onearg second-ready
    end
end
`)
	want := argWant("ready")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want only the first matching branch (%q)", h.log, want)
	}
}

// TestMatchModes pins the three pattern languages: exact literals, Go
// path.Match globs applied to the complete value without crossing slashes,
// and unanchored Go regular expressions — plus the -- option terminator.
func TestMatchModes(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	h.run(t, `match wg0 do
    case --glob 'wg*' do
        onearg wireguard
    end
end
match a/b do
    case --glob 'a*' do
        onearg crossed
    end
    default do
        onearg no-cross
    end
end
match 10.0.0.1 do
    case --regexp '0\.0\.' do
        onearg unanchored
    end
end
match 'a*b' do
    case a*b do
        onearg literal-star
    end
end
match --weird do
    case -- --weird do
        onearg terminator
    end
end
`)
	want := argWant("wireguard", "no-cross", "unanchored", "literal-star", "terminator")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

func TestMatchEmptyValueAndPattern(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	h.run(t, `match '' do
    case '' do
        onearg exact
    end
end
match '' do
    case --regexp '^$' do
        onearg regexp
    end
end
`)
	want := argWant("exact", "regexp")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestMatchExpandedPatterns pins that patterns expand once, when the match
// statement runs, and that expanded data can never become structure: an
// argument spelling an option is a pattern unless written unquoted.
func TestMatchExpandedPatterns(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	h.run(t, `env EXPECTED=ready
match ready do
    case $EXPECTED do
        onearg expanded
    end
end
env OPT=--glob
match --glob do
    case $OPT do
        onearg option-as-pattern
    end
    case '--glob' do
        onearg quoted
    end
end
`)
	want := argWant("expanded", "option-as-pattern")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestMatchNoMatchAndDefault pins the no-match behavior: success without
// executing anything, both streams preserved; the default branch runs when
// present.
func TestMatchNoMatchAndDefault(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emit", emitter("kept\n", "diag\n"))
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	h.run(t, `emit
match unknown do
    case ready do
        onearg unreachable
    end
end
`)
	if want := []string(nil); !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want no branch execution", h.log)
	}
	if got, want := h.state.Stdout(), "kept\n"; got != want {
		t.Errorf("stdout = %q; want %q preserved", got, want)
	}
	if got, want := h.state.Stderr(), "diag\n"; got != want {
		t.Errorf("stderr = %q; want %q preserved", got, want)
	}

	h.run(t, `match unknown do
    case ready do
        onearg unreachable
    end
    default do
        onearg fallback
    end
end
`)
	want := argWant("fallback")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want the default branch (%q)", h.log, want)
	}
}

// TestMatchEmptyBlocks pins that an empty match block and empty branch
// bodies are valid and succeed.
func TestMatchEmptyBlocks(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	h.run(t, "match x do\nend\nmatch x do\n    case x do\n    end\nend\n")
	if len(h.log) != 0 {
		t.Errorf("log = %q; want no execution", h.log)
	}
}

// TestMatchOptionsPrecedePatterns pins that options are recognized only in
// the leading position: once a pattern is seen, every remaining argument —
// however it spells — is a literal pattern.
func TestMatchOptionsPrecedePatterns(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	h.run(t, `match --glob do
    case x --glob do
        onearg trailing-option-is-pattern
    end
    default do
        onearg unreachable
    end
end
match -- do
    case foo -- do
        onearg terminator-is-pattern
    end
end
match --weird do
    case x --weird do
        onearg unknown-shape-is-pattern
    end
end
`)
	want := argWant("trailing-option-is-pattern", "terminator-is-pattern", "unknown-shape-is-pattern")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestMatchUnselectedInvalidPatterns pins that every case's patterns are
// validated before any branch executes — even when an earlier case already
// matched, and even in branches that would never run.
func TestMatchUnselectedInvalidPatterns(t *testing.T) {
	for _, tc := range []struct {
		name, script, wantErr string
	}{
		{
			name: "invalid regexp",
			script: `match x do
    case --regexp '[' do
        onearg never
    end
end
`,
			wantErr: `2:19-22: invalid regular expression`,
		},
		{
			name: "invalid glob",
			script: `match x do
    case --glob '[' do
        onearg never
    end
end
`,
			wantErr: `2:17-20: invalid glob pattern`,
		},
		{
			name: "invalid pattern after a matching case",
			script: `match x do
    case x do
        onearg matched
    end
    case --regexp '[' do
        onearg never
    end
end
`,
			wantErr: `invalid regular expression`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, context.Background(), nil, nil)
			mustRegister(t, h, "onearg", &argRecorder{h: h})
			err := h.runErr(t, tc.script)
			if !errors.Is(err, testscript.ErrUsage) {
				t.Fatalf("err = %v; want a usage failure", err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v; want it to contain %q", err, tc.wantErr)
			}
			if len(h.log) != 0 {
				t.Errorf("log = %q; want no branch execution", h.log)
			}
		})
	}
}

// TestMatchStructuralValidation pins the structural contract: only case and
// default declarations, with nested blocks, patterns, one final default,
// plain headers, and strict arity.
func TestMatchStructuralValidation(t *testing.T) {
	for _, tc := range []struct {
		name, script, wantErr string
	}{
		{
			name: "stray statement",
			script: `match x do
    echo stray
end
`,
			wantErr: `unexpected "echo" declaration in a match block; write case or default`,
		},
		{
			name: "case without block",
			script: `match x do
    case ready
end
`,
			wantErr: "a case declaration requires a block",
		},
		{
			name: "case without patterns",
			script: `match x do
    case do
    end
end
`,
			wantErr: "a case declaration requires at least one pattern",
		},
		{
			name: "default with arguments",
			script: `match x do
    default extra do
    end
end
`,
			wantErr: "a default declaration takes no arguments",
		},
		{
			name: "second default",
			script: `match x do
    default do
    end
    default do
    end
end
`,
			wantErr: "a second default declaration",
		},
		{
			name: "default before a case",
			script: `match x do
    default do
    end
    case x do
    end
end
`,
			wantErr: "a case declaration cannot follow the default declaration",
		},
		{
			name: "expectation on a declaration",
			script: `match x do
    ! case ready do
    end
end
`,
			wantErr: "case declarations take no conditions, expectations, or background markers",
		},
		{
			name: "condition on a declaration",
			script: `match x do
    [GOOS:linux] case ready do
    end
end
`,
			wantErr: "case declarations take no conditions, expectations, or background markers",
		},
		{
			name: "background on a declaration",
			script: `match x do
    case ready &job do
    end
end
`,
			wantErr: "case declarations take no conditions, expectations, or background markers",
		},
		{
			name: "condition on default",
			script: `match x do
    [GOOS:linux] default do
    end
end
`,
			wantErr: "default declarations take no conditions, expectations, or background markers",
		},
		{
			name: "unknown option",
			script: `match x do
    case --weird x do
    end
end
`,
			wantErr: "unknown option",
		},
		{
			name:    "no value",
			script:  "match do\ncase x do\nend\nend\n",
			wantErr: "invalid usage",
		},
		{
			name:    "two values",
			script:  "match a b do\ncase a do\nend\nend\n",
			wantErr: "invalid usage",
		},
		{
			name:    "missing block",
			script:  "match value\n",
			wantErr: "command has no block",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, context.Background(), nil, nil)
			mustRegister(t, h, "onearg", &argRecorder{h: h})
			err := h.runErr(t, tc.script)
			if !errors.Is(err, testscript.ErrUsage) {
				t.Fatalf("err = %v; want a usage failure", err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v; want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

// TestMatchBackgroundRejected pins that the background form is rejected
// before any side effect.
func TestMatchBackgroundRejected(t *testing.T) {
	for _, script := range []string{
		"match x & do\n    case x do\n        onearg never\n    end\nend\n",
		"match x &job do\n    case x do\n        onearg never\n    end\nend\n",
	} {
		h := newHarness(t, context.Background(), nil, nil)
		mustRegister(t, h, "onearg", &argRecorder{h: h})
		err := h.runErr(t, script)
		if !errors.Is(err, testscript.ErrUsage) || !strings.Contains(err.Error(), "cannot be run in background") {
			t.Fatalf("err = %v; want the background rejection", err)
		}
		if len(h.log) != 0 {
			t.Errorf("log = %q; want the rejection before any side effect", h.log)
		}
	}
}

// TestMatchBranchOutcomePreserved pins that the selected branch's outcome
// propagates untouched: classified failures, control outcomes, and the
// branch statements' original locations.
func TestMatchBranchOutcomePreserved(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "exists", testscript.Exists())
	err := h.runErr(t, `match ready do
    case ready do
        exists missing.txt
    end
end
`)
	if !errors.Is(err, testscript.ErrAssertion) {
		t.Fatalf("err = %v; want the branch's assertion failure", err)
	}
	if want := "testscript.txt:3"; !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v; want the branch statement's location %q", err, want)
	}

	// The branch's expectation belongs to its statements: a negated command
	// inside the branch is handled there.
	h2 := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h2, "exists", testscript.Exists())
	h2.run(t, `match ready do
    case ready do
        ! exists missing.txt
    end
end
`)

	// A tolerance prefix on the match statement absorbs a branch failure,
	// exactly as the engine evaluates it.
	h3 := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h3, "exists", testscript.Exists())
	h3.run(t, `? match ready do
    case ready do
        exists missing.txt
    end
end
echo after
`)
	if got := h3.state.Stdout(); got != "after\n" {
		t.Errorf("stdout = %q; want the tolerated branch to continue the script", got)
	}
}

// TestMatchStopPropagates pins that a stop inside a branch ends the script
// cleanly — a control outcome, not a failure.
func TestMatchStopPropagates(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	out := h.run(t, `match ready do
    case ready do
        stop done
    end
end
echo unreachable
`)
	if strings.Contains(out, "unreachable") {
		t.Errorf("transcript = %q; want the stop to end the script", out)
	}
}

// TestMatchOutputCapture pins the engine integration: a match executed
// through a capture-carrying invocation reports the selected branch's
// output in the result and keeps it out of the state's buffers.
func TestMatchOutputCapture(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	var res testscript.Result
	mustRegister(t, h, "emit", emitter("outer\n", ""))
	mustRegister(t, h, "matchcap", testscript.Command(
		testscript.CmdUsage{Summary: "match under a capture", Block: "<case declarations...>"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			res = inv.Invoke(testscript.Call{
				Name:          "match",
				Args:          []testscript.Arg{testscript.Literal("x")},
				Block:         inv.Block(),
				CaptureOutput: true,
			})
			return res.Err
		})}))
	mustRegister(t, h, "emit", emitter("outer\n", ""))
	h.run(t, `emit
matchcap do
    case x do
        echo branch
    end
end
`)
	if want := "branch\n"; res.Stdout != want {
		t.Errorf("captured stdout = %q; want %q", res.Stdout, want)
	}
	if got, want := h.state.Stdout(), "outer\n"; got != want {
		t.Errorf("stdout buffer = %q; want the enclosing output preserved", got)
	}
}

// TestMatchCompositionIter pins the branching pattern over an iteration:
// one match per iteration value.
func TestMatchCompositionIter(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	h.run(t, `iter values STATE ready pending failed do
    match $STATE do
        case ready do
            onearg operational
        end
        case pending do
            onearg initializing
        end
        case failed do
            onearg unavailable
        end
    end
end
`)
	want := argWant("operational", "initializing", "unavailable")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestMatchNested pins nested match commands: an ordinary structural
// composition.
func TestMatchNested(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	h.run(t, `match production do
    case production do
        match tcp do
            case tcp do
                onearg selected
            end
        end
    end
    default do
        onearg unexpected
    end
end
`)
	want := argWant("selected")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestMatchWithComposition pins that the branch executes in the existing
// scope: commands bound by an enclosing with stay available, and the scope
// still disposes.
func TestMatchWithComposition(t *testing.T) {
	h := withResourceHarness(t)
	h.run(t, `with open db do
    match ready do
        case ready do
            use
        end
    end
end
`)
	want := []string{"use db", "close db"}
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestMatchBackgroundOwnership pins that match creates no scope of its own:
// operations started inside a branch are owned where a plain statement
// would own them.
func TestMatchBackgroundOwnership(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "cancel", testscript.Cancel())
	h.run(t, `match ready do
    case ready do
        worker &w
    end
end
cancel *w
wait *w
`)
	if !slices.Equal(h.log, []string{"start w", "cause canceled by request"}) {
		t.Errorf("log = %q; want the worker started and collected", h.log)
	}
}

// TestMatchCancellationDuringBranch pins that a cancellation spent inside
// the branch propagates as the context outcome, with no later branch or
// statement running.
func TestMatchCancellationDuringBranch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newHarness(t, ctx, nil, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	mustRegister(t, h, "hold", testscript.Command(
		testscript.CmdUsage{Summary: "block until released"},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				close(started)
				<-release
				return "", "", nil
			}, nil
		}}))

	done := make(chan error, 1)
	go func() {
		var log strings.Builder
		done <- h.engine.Execute(
			h.state,
			"testscript.txt",
			bufio.NewReader(strings.NewReader(
				"match x do\ncase x do\nhold\nend\ncase y do\nhold\nend\nend\necho unreachable\n")),
			&log,
		)
	}()
	<-started
	cancel()
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v; want the context outcome propagated", err)
	}
}

// TestMatchCanceledBeforeBegin pins the cancellation check before branch
// selection: nothing executes, and the context outcome propagates.
func TestMatchCanceledBeforeBegin(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	mustRegister(t, h, "spentmatch", testscript.Command(
		testscript.CmdUsage{Summary: "match under an already-expired context", Block: "<case declarations...>"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			return inv.Invoke(testscript.Call{
				Name:  "match",
				Args:  []testscript.Arg{testscript.Literal("x")},
				Block: inv.Block(),
				Derive: func(p context.Context) (context.Context, context.CancelFunc) {
					return context.WithDeadline(p, time.Now().Add(-time.Second))
				},
			}).Err
		})}))
	err := h.runErr(t, "spentmatch do\ncase x do\nonearg never\nend\nend\n")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v; want the context outcome propagated", err)
	}
	if len(h.log) != 0 {
		t.Errorf("log = %q; want no branch execution", h.log)
	}
}

// TestMatchEnvironmentPersists pins that environment mutations inside the
// selected branch persist, like any block execution — match adds no
// isolation of its own.
func TestMatchEnvironmentPersists(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	h.run(t, `match ready do
    case ready do
        env PERSISTED=yes
    end
end
`)
	if v, ok := h.state.LookupEnv("PERSISTED"); !ok || v != "yes" {
		t.Errorf("PERSISTED = %q, %v; want the branch's mutation to persist", v, ok)
	}
}

func TestMatchHelp(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	out := h.run(t, "help match\n")
	if !strings.Contains(out, "match VALUE") {
		t.Errorf("transcript:\n%s\nwant the match usage", out)
	}
	if !strings.Contains(out, "run the branch whose patterns match a value") {
		t.Errorf("transcript:\n%s\nwant the match summary", out)
	}
}
