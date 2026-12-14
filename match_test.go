// Composition tests for the built-in match command: the matching modes —
// built-in and custom — structural validation, selection and execution
// semantics, output preservation, and composition with iter, with, and
// background operations — all through the public surface.

package testscript_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// rangeMatcher compiles a lo:hi numeric range pattern: a value within the
// bounds, both included, matches, and a value that is not a number is a
// non-match. It exercises the public matcher contract from outside the
// engine package.
func rangeMatcher(pattern string) (testscript.Predicate, error) {
	lo, hi, found := strings.Cut(pattern, ":")
	if !found {
		return nil, fmt.Errorf("range %q: write lo:hi", pattern)
	}
	lower, err := strconv.Atoi(lo)
	if err != nil {
		return nil, fmt.Errorf("range %q: invalid lower bound: %v", pattern, err)
	}
	upper, err := strconv.Atoi(hi)
	if err != nil {
		return nil, fmt.Errorf("range %q: invalid upper bound: %v", pattern, err)
	}
	if lower > upper {
		return nil, fmt.Errorf("range %q: lower bound above upper", pattern)
	}
	return func(_ context.Context, value string) (bool, error) {
		n, err := strconv.Atoi(value)
		if err != nil {
			return false, nil
		}
		return n >= lower && n <= upper, nil
	}, nil
}

// prefixMatcher compiles one literal prefix, as a second independent mode.
func prefixMatcher(pattern string) (testscript.Predicate, error) {
	return func(_ context.Context, value string) (bool, error) {
		return strings.HasPrefix(value, pattern), nil
	}, nil
}

// tracedMatcher reports every compilation and evaluation through the
// harness log, so a test can pin the matcher lifecycle. The pattern "bad"
// never compiles; the value "error" never evaluates.
type tracedMatcher struct {
	h *harness
}

func (m *tracedMatcher) compile(pattern string) (testscript.Predicate, error) {
	m.h.appendLog("compile " + pattern)
	if pattern == "bad" {
		return nil, fmt.Errorf("pattern %q is bad", pattern)
	}
	return func(_ context.Context, value string) (bool, error) {
		if value == "error" {
			return false, fmt.Errorf("evaluation of %s failed", pattern)
		}
		m.h.appendLog("eval " + pattern + "=" + value)
		return value == pattern, nil
	}, nil
}

// TestMatchCustomMatcher pins that a matcher supplied through
// MatchWithMatchers behaves like a built-in mode: the option selects it,
// multiple patterns are a logical OR, a non-match falls through to later
// cases and the default, and modes mix within one match block.
func TestMatchCustomMatcher(t *testing.T) {
	cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"range": rangeMatcher})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	mustRegister(t, h, "match", cmd)
	h.run(t, `match 1400 do
    case --range 1280:1500 do
        onearg valid
    end
    case --range 0:100 do
        onearg small
    end
end
match 90 do
    case --range 0:50 80:100 do
        onearg or
    end
end
match abc do
    case --range 0:100 do
        onearg never
    end
    default do
        onearg fallback
    end
end
match 1400 do
    case ready do
        onearg exact-unselected
    end
    case --range 1280:1500 do
        onearg ranged
    end
end
`)
	want := argWant("valid", "or", "fallback", "ranged")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestMatchExactOption pins that the literal default is selectable
// explicitly through the same table as the custom modes.
func TestMatchExactOption(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	h.run(t, `match x do
    case --exact x do
        onearg exact
    end
end
match 'a*b' do
    case --exact a*b do
        onearg literal
    end
end
match x do
    case --exact y do
        onearg never
    end
    default do
        onearg fallback
    end
end
`)
	want := argWant("exact", "literal", "fallback")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestMatchConstructorValidation pins the registry validation: invalid
// names, nil matchers, and built-in collisions are configuration errors
// reported before any script can run, and a registry of nothing but the
// built-ins always constructs.
func TestMatchConstructorValidation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		matchers map[string]testscript.Matcher
		wantErr  string
	}{
		{"uppercase", map[string]testscript.Matcher{"Range": rangeMatcher}, `invalid matcher name "Range"`},
		{"empty name", map[string]testscript.Matcher{"": rangeMatcher}, `invalid matcher name ""`},
		{"leading hyphen", map[string]testscript.Matcher{"-range": rangeMatcher}, `invalid matcher name "-range"`},
		{"trailing hyphen", map[string]testscript.Matcher{"range-": rangeMatcher}, `invalid matcher name "range-"`},
		{"double hyphen", map[string]testscript.Matcher{"a--b": rangeMatcher}, `invalid matcher name "a--b"`},
		{"digit start", map[string]testscript.Matcher{"9range": rangeMatcher}, `invalid matcher name "9range"`},
		{"stray character", map[string]testscript.Matcher{"a.b": rangeMatcher}, `invalid matcher name "a.b"`},
		{"nil matcher", map[string]testscript.Matcher{"range": nil}, `nil matcher "range"`},
		{"exact collision", map[string]testscript.Matcher{"exact": rangeMatcher}, `matcher "exact" collides with a built-in matching mode`},
		{"glob collision", map[string]testscript.Matcher{"glob": rangeMatcher}, `matcher "glob" collides with a built-in matching mode`},
		{"regexp collision", map[string]testscript.Matcher{"regexp": rangeMatcher}, `matcher "regexp" collides with a built-in matching mode`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := testscript.MatchWithMatchers(tc.matchers)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v; want it to contain %q", err, tc.wantErr)
			}
		})
	}
	if _, err := testscript.MatchWithMatchers(nil); err != nil {
		t.Errorf("nil registry: %v; want the built-in command", err)
	}
	if _, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{}); err != nil {
		t.Errorf("empty registry: %v; want the built-in command", err)
	}
}

// TestMatchRegistryDefensiveCopy pins that the constructor copies the
// supplied registry: edits after construction neither swap a matcher nor
// add a mode.
func TestMatchRegistryDefensiveCopy(t *testing.T) {
	matchers := map[string]testscript.Matcher{"range": rangeMatcher}
	cmd, err := testscript.MatchWithMatchers(matchers)
	if err != nil {
		t.Fatal(err)
	}
	matchers["range"] = func(string) (testscript.Predicate, error) {
		return nil, errors.New("replaced matcher must be unreachable")
	}
	matchers["ghost"] = rangeMatcher

	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	mustRegister(t, h, "match", cmd)
	h.run(t, `match 1400 do
    case --range 1280:1500 do
        onearg original-matcher
    end
end
`)
	want := argWant("original-matcher")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
	err = h.runErr(t, `match 1400 do
    case --ghost 0:1500 do
        onearg never
    end
end
`)
	if !errors.Is(err, testscript.ErrUsage) || !strings.Contains(err.Error(), `unknown option "--ghost"`) {
		t.Fatalf("err = %v; want the unknown-option rejection", err)
	}
}

// TestMatchIndependentMatcherSets pins that different command instances
// carry different modes without interfering.
func TestMatchIndependentMatcherSets(t *testing.T) {
	rangeCmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"range": rangeMatcher})
	if err != nil {
		t.Fatal(err)
	}
	prefixCmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"prefix": prefixMatcher})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	mustRegister(t, h, "matchr", rangeCmd)
	mustRegister(t, h, "matchp", prefixCmd)
	h.run(t, `matchr 1400 do
    case --range 1280:1500 do
        onearg ranged
    end
end
matchp wireguard0 do
    case --prefix wireguard do
        onearg prefixed
    end
end
`)
	want := argWant("ranged", "prefixed")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
	// Each set knows only its own mode.
	for _, tc := range []struct{ name, script string }{
		{"range mode is not a prefix mode", "matchp wireguard0 do\ncase --range 0:10 do\nonearg never\nend\nend\n"},
		{"prefix mode is not a range mode", "matchr 1400 do\ncase --prefix wireguard do\nonearg never\nend\nend\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, context.Background(), nil, nil)
			mustRegister(t, h, "onearg", &argRecorder{h: h})
			mustRegister(t, h, "matchr", rangeCmd)
			mustRegister(t, h, "matchp", prefixCmd)
			err := h.runErr(t, tc.script)
			if !errors.Is(err, testscript.ErrUsage) || !strings.Contains(err.Error(), "unknown option") {
				t.Fatalf("err = %v; want the unknown-option rejection", err)
			}
			if !strings.Contains(err.Error(), "the matching modes are") {
				t.Errorf("err = %v; want the mode listing", err)
			}
		})
	}
}

// TestMatchUnknownOptionListsModes pins that the unknown-option diagnostic
// names every mode the command was built with, in sorted order — for the
// default command too.
func TestMatchUnknownOptionListsModes(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"trace": (&tracedMatcher{h: h}).compile})
	if err != nil {
		t.Fatal(err)
	}
	mustRegister(t, h, "match", cmd)
	err = h.runErr(t, "match x do\ncase --bogus x do\nend\nend\n")
	if !errors.Is(err, testscript.ErrUsage) {
		t.Fatalf("err = %v; want a usage failure", err)
	}
	want := `unknown option "--bogus"; the matching modes are --exact, --glob, --regexp, --trace`
	if !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v; want it to contain %q", err, want)
	}

	h2 := newHarness(t, context.Background(), nil, nil)
	err = h2.runErr(t, "match x do\ncase --bogus x do\nend\nend\n")
	if !errors.Is(err, testscript.ErrUsage) {
		t.Fatalf("err = %v; want a usage failure", err)
	}
	want = `unknown option "--bogus"; the matching modes are --exact, --glob, --regexp`
	if !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v; want it to contain %q", err, want)
	}
}

// TestMatchCustomLifecycle pins the compilation and evaluation lifecycle
// through an instrumented matcher: every pattern compiles exactly once per
// invocation, unselected branches included; evaluation visits patterns in
// argument order and cases in source order, short-circuiting on the first
// match; and a second invocation compiles afresh — there is no
// cross-invocation cache.
func TestMatchCustomLifecycle(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"trace": (&tracedMatcher{h: h}).compile})
	if err != nil {
		t.Fatal(err)
	}
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	mustRegister(t, h, "match", cmd)
	h.run(t, `match b do
    case --trace a b do
        onearg first-pattern-matched
    end
    case --trace b do
        onearg unreachable
    end
end
match b do
    case --trace b do
        onearg second-invocation
    end
end
`)
	want := []string{
		// Compilation: every pattern of every case, before evaluation.
		"compile a", "compile b", "compile b",
		// Evaluation: the first case's patterns in order, short-circuiting
		// on the match; the second case compiled but never evaluated.
		"eval a=b", "eval b=b",
	}
	want = append(want, argWant("first-pattern-matched")...)
	// The second invocation compiles and evaluates afresh.
	want = append(want, "compile b", "eval b=b")
	want = append(want, argWant("second-invocation")...)
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestMatchCustomCompileError pins that a pattern a custom mode cannot
// compile is a usage failure naming the pattern's written location — in an
// unselected branch too — and that it stays terminal under !.
func TestMatchCustomCompileError(t *testing.T) {
	build := func(t *testing.T) *harness {
		t.Helper()
		h := newHarness(t, context.Background(), nil, nil)
		cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"trace": (&tracedMatcher{h: h}).compile})
		if err != nil {
			t.Fatal(err)
		}
		mustRegister(t, h, "onearg", &argRecorder{h: h})
		mustRegister(t, h, "match", cmd)
		return h
	}

	h := build(t)
	err := h.runErr(t, `match x do
    case x do
        onearg matched
    end
    case --trace bad do
        onearg never
    end
end
`)
	if !errors.Is(err, testscript.ErrUsage) {
		t.Fatalf("err = %v; want a usage failure", err)
	}
	// Line 5's "bad" argument spans columns 18-21; the exact case's
	// pattern compiles without reaching the traced mode.
	if want := `5:18-21: pattern "bad" is bad`; !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v; want it to contain %q", err, want)
	}
	if got, want := h.log, []string{"compile bad"}; !slices.Equal(got, want) {
		t.Errorf("log = %q; want %q", got, want)
	}

	// A usage failure satisfies no negative assertion.
	h2 := build(t)
	err = h2.runErr(t, `! match x do
    case --trace bad do
        onearg never
    end
end
`)
	if !errors.Is(err, testscript.ErrUsage) {
		t.Fatalf("err = %v; want the usage failure reported under !", err)
	}
}

// TestMatchPredicateFailure pins that a predicate's evaluation failure is
// an operation failure located at its pattern: it terminates the command,
// never falls back to the default branch, and is tolerated only by an
// explicit ?.
func TestMatchPredicateFailure(t *testing.T) {
	build := func(t *testing.T) *harness {
		t.Helper()
		h := newHarness(t, context.Background(), nil, nil)
		cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"trace": (&tracedMatcher{h: h}).compile})
		if err != nil {
			t.Fatal(err)
		}
		mustRegister(t, h, "onearg", &argRecorder{h: h})
		mustRegister(t, h, "match", cmd)
		return h
	}

	h := build(t)
	err := h.runErr(t, `match error do
    case --trace x do
        onearg never
    end
    default do
        onearg fallback-never
    end
end
`)
	if !errors.Is(err, testscript.ErrOperation) {
		t.Fatalf("err = %v; want an operation failure", err)
	}
	// Line 2's "x" argument spans columns 18-19.
	if want := `2:18-19: evaluation of x failed`; !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v; want it to contain %q", err, want)
	}
	if got, want := h.log, []string{"compile x"}; !slices.Equal(got, want) {
		t.Errorf("log = %q; want the compile without any branch execution %q", got, want)
	}

	// The "?" prefix tolerates the classified failure.
	h2 := build(t)
	h2.run(t, `? match error do
    case --trace x do
        onearg never
    end
end
`)
}

// TestMatchPredicateCancellation pins that a predicate's context is the
// invocation's: cancellation spent inside a predicate propagates as the
// context outcome, with no later branch or statement running.
func TestMatchPredicateCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newHarness(t, ctx, nil, nil)
	started := make(chan struct{})
	block := func(string) (testscript.Predicate, error) {
		return func(ctx context.Context, _ string) (bool, error) {
			close(started)
			<-ctx.Done()
			return false, ctx.Err()
		}, nil
	}
	cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"block": block})
	if err != nil {
		t.Fatal(err)
	}
	mustRegister(t, h, "match", cmd)

	done := make(chan error, 1)
	go func() {
		var log strings.Builder
		done <- h.engine.Execute(
			h.state,
			"testscript.txt",
			bufio.NewReader(strings.NewReader(
				"match v do\ncase zz do\nonearg never\nend\ncase --block v do\nonearg never\nend\nend\necho unreachable\n")),
			&log,
		)
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v; want the context outcome propagated", err)
	}
	if slices.Contains(h.log, "unreachable") {
		t.Errorf("log = %q; want no later statement", h.log)
	}
}

// TestMatchPredicateDeadline pins that a deadline a predicate reports keeps
// its engine form: the outcome is the context outcome, not an operation
// failure, so no expectation absorbs it.
func TestMatchPredicateDeadline(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	deadline := func(string) (testscript.Predicate, error) {
		return func(context.Context, string) (bool, error) {
			return false, context.DeadlineExceeded
		}, nil
	}
	cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"deadline": deadline})
	if err != nil {
		t.Fatal(err)
	}
	mustRegister(t, h, "match", cmd)
	err = h.runErr(t, `match v do
    case --deadline v do
        onearg never
    end
end
`)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v; want the context outcome propagated", err)
	}
	if errors.Is(err, testscript.ErrOperation) {
		t.Errorf("err = %v; want it classified as a context outcome, not an operation failure", err)
	}

	// No expectation absorbs a context outcome.
	h2 := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h2, "match", cmd)
	err = h2.runErr(t, `? match v do
    case --deadline v do
        onearg never
    end
end
`)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v; want the deadline reported under ?", err)
	}
}

// TestMatchCancellationBetweenCompilations pins the context check between
// pattern compilations: cancellation spent while one pattern compiles ends
// the command before the next pattern compiles or any predicate runs.
func TestMatchCancellationBetweenCompilations(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newHarness(t, ctx, nil, nil)
	started := make(chan struct{})
	gate := make(chan struct{})
	compile := func(pattern string) (testscript.Predicate, error) {
		h.appendLog("compile " + pattern)
		if pattern == "gate" {
			close(started)
			<-gate
		}
		return func(_ context.Context, _ string) (bool, error) {
			h.appendLog("eval " + pattern)
			return false, nil
		}, nil
	}
	cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"gate": compile})
	if err != nil {
		t.Fatal(err)
	}
	mustRegister(t, h, "match", cmd)

	done := make(chan error, 1)
	go func() {
		var log strings.Builder
		done <- h.engine.Execute(
			h.state,
			"testscript.txt",
			bufio.NewReader(strings.NewReader(
				"match v do\ncase --gate a gate b do\nonearg never\nend\nend\n")),
			&log,
		)
	}()
	<-started // the "gate" pattern is compiling
	cancel()
	close(gate)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v; want the context outcome propagated", err)
	}
	// The context check between compilations stopped the loop after the
	// gated pattern: "b" never compiled and no predicate ran.
	want := []string{"compile a", "compile gate"}
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestMatchSpentContextBeforeCompile pins that the context check precedes
// compilation: under an already-expired deadline an invalid pattern is
// never compiled or reported — the context outcome propagates.
func TestMatchSpentContextBeforeCompile(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	traced := &tracedMatcher{h: h}
	cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"trace": traced.compile})
	if err != nil {
		t.Fatal(err)
	}
	mustRegister(t, h, "match", cmd)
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
	err = h.runErr(t, `spentmatch do
    case --trace bad do
        onearg never
    end
end
`)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v; want the context outcome propagated", err)
	}
	if len(h.log) != 0 {
		t.Errorf("log = %q; want no compilation under the spent context", h.log)
	}
}

// TestMatchNilPredicate pins that a matcher reporting success without a
// predicate is an engine-classified failure located at its pattern, not a
// crash — and that no expectation absorbs it.
func TestMatchNilPredicate(t *testing.T) {
	newH := func(t *testing.T) *harness {
		t.Helper()
		h := newHarness(t, context.Background(), nil, nil)
		broken := func(string) (testscript.Predicate, error) { return nil, nil }
		cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"broken": broken})
		if err != nil {
			t.Fatal(err)
		}
		mustRegister(t, h, "match", cmd)
		return h
	}

	err := newH(t).runErr(t, "match v do\ncase --broken v do\nend\nend\n")
	if !strings.Contains(err.Error(), "matcher returned a nil predicate") {
		t.Fatalf("err = %v; want the nil-predicate internal error", err)
	}
	if want := "2:15-16: matcher returned a nil predicate"; !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v; want it located at the pattern %q", err, want)
	}

	// No expectation absorbs an engine-classified failure.
	err = newH(t).runErr(t, "! match v do\ncase --broken v do\nend\nend\n")
	if !strings.Contains(err.Error(), "matcher returned a nil predicate") {
		t.Fatalf("err = %v; want the failure reported under !", err)
	}
}

// TestMatchHelpListsModes pins that a command's help names the modes it
// carries.
func TestMatchHelpListsModes(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"trace": (&tracedMatcher{h: h}).compile})
	if err != nil {
		t.Fatal(err)
	}
	mustRegister(t, h, "match", cmd)
	out := h.run(t, "help -v match\n")
	collapsed := strings.Join(strings.Fields(out), " ")
	want := "This command's matching modes are --exact, --glob, --regexp, --trace;"
	if !strings.Contains(collapsed, want) {
		t.Errorf("transcript:\n%s\nwant the mode listing %q", out, want)
	}
}

// TestMatchCustomOptionSafety pins that quoted and expanded arguments are
// always patterns, for a custom mode's option too: expanded data can never
// select a mode.
func TestMatchCustomOptionSafety(t *testing.T) {
	cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"prefix": prefixMatcher})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	mustRegister(t, h, "match", cmd)
	h.run(t, `env OPT=--prefix
match --prefix do
    case $OPT do
        onearg expanded-is-pattern
    end
end
match --prefix do
    case '--prefix' do
        onearg quoted-is-pattern
    end
end
`)
	want := argWant("expanded-is-pattern", "quoted-is-pattern")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestMatchConcurrentStates pins that one match command with a custom mode
// serves concurrent executions on independent states.
func TestMatchConcurrentStates(t *testing.T) {
	cmd, err := testscript.MatchWithMatchers(map[string]testscript.Matcher{"range": rangeMatcher})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "match-range", cmd)

	script := "match-range 1400 do\ncase --range 1280:1500 do\nend\ncase --range 0:100 do\nend\nend\n"
	const runs = 8
	var wg sync.WaitGroup
	errs := make([]error, runs)
	for i := 0; i < runs; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			state, err := testscript.NewState(context.Background(), h.dir, nil)
			if err != nil {
				errs[i] = err
				return
			}
			var log strings.Builder
			errs[i] = h.engine.Execute(state, "testscript.txt", bufio.NewReader(strings.NewReader(script)), &log)
			if err := state.CloseAndWait(&log); err != nil && errs[i] == nil {
				errs[i] = err
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("run %d: %v", i, err)
		}
	}
}
