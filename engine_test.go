// Characterization tests for the execution engine.
//
// They pin the current behavior of the transcript, conditions, negation and
// tolerance prefixes, background commands, cancellation, stop, and source
// locations. Deficiencies that the execution core refactoring intentionally
// corrects are marked with "deficient:" comments; when a correction lands, the
// corresponding expectation is updated in the same commit.

package testscript

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var testElapsed = regexp.MustCompile(`\((?:\d+m)?\d+(?:\.\d+)?(?:ms|s)\)`)

func testEngine() *Engine {
	e := NewEngine()
	// Mirror the "exec" condition that scripttest adds, so background tests
	// can guard subprocesses portably.
	_ = e.RegisterCond("exec", CachedCondition("<suffix> names an executable in the process PATH",
		func(name string) (bool, error) {
			_, err := exec.LookPath(name)
			return err == nil, nil
		}))
	// Deterministic cancellation source for the negation tests.
	_ = e.Register("cancelsleep", cancelsleep())
	return e
}

// scriptResult carries the outcome of one runScript invocation.
type scriptResult struct {
	Transcript string // elapsed times collapse to "(ELAPSED)"
	Workdir    string
	State      *State
	Err        error
	Execution  // the summary ExecuteWith reports; zero through Execute
}

// Text renders the error with the work directory collapsed to "$WORK".
func (r *scriptResult) Text() string {
	if r.Err == nil {
		return ""
	}
	return strings.ReplaceAll(r.Err.Error(), r.Workdir, "$WORK")
}

// runScript executes script in a fresh State whose working directory is a
// fresh directory seeded with files.
//
// runScript does not close the State: tests that start background commands
// must call CloseAndWait themselves. An optional final ExecuteOptions runs
// the script through ExecuteWith with that log as its transcript writer.
func runScript(
	t *testing.T,
	ctx context.Context,
	e *Engine,
	env []string,
	files map[string]string,
	script string,
	opts ...ExecuteOptions,
) *scriptResult {
	t.Helper()
	if env == nil {
		env = []string{"PATH=" + os.Getenv("PATH")}
	}
	dir := t.TempDir()
	for name, data := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	s, err := NewState(ctx, dir, env)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	var summary Execution
	if len(opts) > 0 {
		if opts[0].Log == nil {
			opts[0].Log = &log
		}
		summary, err = e.ExecuteWith(s, "testscript.txt", bufio.NewReader(strings.NewReader(script)), opts[0])
	} else {
		err = e.Execute(s, "testscript.txt", bufio.NewReader(strings.NewReader(script)), &log)
	}
	return &scriptResult{
		Transcript: strings.ReplaceAll(testElapsed.ReplaceAllString(log.String(), "(ELAPSED)"), dir, "$WORK"),
		Workdir:    dir,
		State:      s,
		Err:        err,
		Execution:  summary,
	}
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestTranscriptSections(t *testing.T) {
	script := `# first section
echo hi

# second section
stdout 'hi'
`
	want := `# first section
> echo hi
[stdout]
hi
# second section
> stdout 'hi'
matched: hi
`
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != want {
		t.Errorf("transcript:\n got:\n%s\nwant:\n%s", res.Transcript, want)
	}
}

func TestTranscriptQuietDiscardsSuccessfulSections(t *testing.T) {
	e := testEngine()
	e.Quiet = true
	script := "echo before\n# only section\necho hi\n# final section\nstop done\n"
	want := "# only section\n# final section\n"
	res := runScript(t, context.Background(), e, nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != want {
		t.Errorf("transcript:\n got: %q\nwant: %q", res.Transcript, want)
	}
}

func TestTranscriptEmptySection(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "# empty section\n")
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != "# empty section\n" {
		t.Errorf("transcript: %q", res.Transcript)
	}
}

type closedLog struct{}

func (closedLog) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestTranscriptWriteErrorPreservesAssertion(t *testing.T) {
	state, err := NewState(t.Context(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer state.CloseAndWait(io.Discard)
	_, err = testEngine().ExecuteWith(state, "script", bufio.NewReader(strings.NewReader(
		"echo ok\nstdout '^different$'\n",
	)), ExecuteOptions{Log: closedLog{}})
	if !errors.Is(err, io.ErrClosedPipe) || !errors.Is(err, ErrAssertion) {
		t.Fatalf("expected transcript error and assertion failure, got %v", err)
	}
	if strings.Count(err.Error(), "closed pipe") != 1 {
		t.Errorf("error = %v; want the write failure reported once", err)
	}
}

func TestExecuteWithFailuresOnly(t *testing.T) {
	for _, tt := range []struct {
		name, script, want string
	}{
		{"headers", "# passing\n\necho ok\n# failing\n\nexec false\n", "# failing\n> exec false\n"},
		{"no headers", "echo ok\nexec false\n", "> echo ok\n[stdout]\nok\n> exec false\n"},
	} {
		res := runScript(t, t.Context(), testEngine(), nil, nil, tt.script, ExecuteOptions{FailuresOnly: true})
		if res.Err == nil {
			t.Fatalf("%s: executed without error", tt.name)
		}
		if res.Transcript != tt.want {
			t.Errorf("%s: transcript = %q; want %q", tt.name, res.Transcript, tt.want)
		}
	}
}

func TestExecutionSummary(t *testing.T) {
	opts := ExecuteOptions{}
	res := runScript(t, t.Context(), testEngine(), nil, nil, "# section\n\n[GOOS:plan9] echo never\n", opts)
	if res.Err != nil || !res.Skipped || res.Stopped {
		t.Errorf("all-skipped: %+v err=%v; want skipped", res, res.Err)
	}

	res = runScript(t, t.Context(), testEngine(), nil, nil, "[GOOS:plan9] echo never\necho always\n", opts)
	if res.Err != nil || res.Skipped || res.Stopped {
		t.Errorf("mixed: %+v err=%v; want not skipped", res, res.Err)
	}

	res = runScript(t, t.Context(), testEngine(), nil, nil, "stop 'finished early'\necho unreachable\n", opts)
	if res.Err != nil || res.Skipped || !res.Stopped || res.Reason != "finished early" {
		t.Errorf("stop: %+v err=%v; want stopped with the reason", res, res.Err)
	}

	res = runScript(t, t.Context(), testEngine(), nil, nil, "", opts)
	if res.Err != nil || res.Skipped || res.Stopped {
		t.Errorf("empty: %+v err=%v; want plain pass", res, res.Err)
	}
}

func TestConditionGuards(t *testing.T) {
	script := "[GOOS:plan9] echo never\n[!GOOS:plan9] echo always\n"
	want := "> [GOOS:plan9] echo never\n[condition not met]\n> [!GOOS:plan9] echo always\n[stdout]\nalways\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != want {
		t.Errorf("transcript:\n got:\n%s\nwant:\n%s", res.Transcript, want)
	}
}

// A suffix value that does not match is simply an inactive condition, not an
// error, even when the suffix carries extra separators.
func TestConditionSuffixMismatchIsNotAnError(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "[GOOS:linux:extra] echo x\n")
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if !strings.Contains(res.Transcript, "[condition not met]") {
		t.Errorf("transcript: %q", res.Transcript)
	}
}

func TestConditionErrors(t *testing.T) {
	tests := []struct {
		line    string
		wantErr string
	}{
		{line: "[nosuch] echo x", wantErr: `testscript.txt:1: unknown condition "nosuch"`},
		{line: "[GOOS] echo x", wantErr: `testscript.txt:1: condition "GOOS" requires a suffix`},
		{line: "[nosuch:x] echo x", wantErr: `testscript.txt:1: unknown condition prefix "nosuch"`},
		{line: "[GOOS:linux] [GOOS] echo x", wantErr: `testscript.txt:1: condition "GOOS" requires a suffix`},
	}
	for _, tt := range tests {
		res := runScript(t, context.Background(), testEngine(), nil, nil, tt.line+"\n")
		if res.Err == nil || res.Err.Error() != tt.wantErr {
			t.Errorf("%q: error = %v; want %q", tt.line, res.Err, tt.wantErr)
		}
	}
}

// TestStopHaltsScriptWithoutError pins that control outcomes pass through
// every prefix: '!' and '?' do not swallow or negate a stop.
func TestStopHaltsScriptWithoutError(t *testing.T) {
	script := "echo before\nstop done\necho after\n"
	want := "> echo before\n[stdout]\nbefore\n> stop done\nstop: done\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != want {
		t.Errorf("transcript:\n got:\n%s\nwant:\n%s", res.Transcript, want)
	}
}

func TestStopPropagatesThroughTolerancePrefixes(t *testing.T) {
	for _, line := range []string{"! stop done", "? stop done"} {
		res := runScript(t, context.Background(), testEngine(), nil, nil, line+"\necho after\n")
		if res.Err != nil {
			t.Fatalf("%q: execute: %v", line, res.Err)
		}
		if strings.Contains(res.Transcript, "after") {
			t.Errorf("%q: execution continued past a stop; transcript: %q", line, res.Transcript)
		}
	}
}

func TestStopWithoutMessage(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "stop\n")
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if !strings.Contains(res.Transcript, "> stop\nstop\n") {
		t.Errorf("transcript: %q", res.Transcript)
	}
}

// TestNegationAndTolerance pins the semantics of the ! and ? prefixes.
//
// Only explicitly classified operation and assertion failures satisfy a
// negative assertion or are tolerated by '?'. Usage errors, unclassified
// errors, engine errors, and cancellation are terminal regardless of the
// prefix. Unknown commands and background misuse fail regardless of prefix.
func TestNegationAndTolerance(t *testing.T) {
	tests := []struct {
		name string

		line string

		wantErr string // "" when the line must pass
	}{
		{
			name: "negated assertion failure passes",
			line: "! exists missing.txt",
		},
		{
			name: "negated operation failure passes",
			line: "! cat missing.txt",
		},
		{
			name:    "negated success fails",
			line:    "! echo hi",
			wantErr: "unexpected success",
		},
		{
			name:    "negated usage error fails",
			line:    "! cmp onearg",
			wantErr: "invalid usage",
		},
		{
			name:    "negated invalid duration fails",
			line:    "! sleep notaduration",
			wantErr: `time: invalid duration "notaduration"`,
		},
		{
			name:    "negated invalid regexp fails",
			line:    "! stdout '['",
			wantErr: "error parsing regexp",
		},
		{
			name:    "negated unclassified start failure fails",
			line:    "! exec /nonexistent-dir-xyz/prog",
			wantErr: "fork/exec /nonexistent-dir-xyz/prog: no such file or directory",
		},
		{
			name:    "negated unknown command fails",
			line:    "! unknown-cmd",
			wantErr: "unknown command",
		},
		{
			// The command observes the cancellation itself, so this exercises
			// the negation rule rather than the loop-boundary check that a
			// pre-cancelled context would hit first.
			name:    "negated cancellation fails",
			line:    "! cancelsleep",
			wantErr: "cancelsleep: context canceled",
		},
		{
			name: "tolerated assertion failure passes",
			line: "? exists missing.txt",
		},
		{
			name: "tolerated operation failure passes",
			line: "? cat missing.txt",
		},
		{
			name: "tolerated success passes",
			line: "? echo hi",
		},
		{
			name:    "tolerated usage error fails",
			line:    "? cmp onearg",
			wantErr: "invalid usage",
		},
		{
			name:    "tolerated unclassified start failure fails",
			line:    "? exec /nonexistent-dir-xyz/prog",
			wantErr: "fork/exec",
		},
		{
			name:    "unknown command fails under ?",
			line:    "? unknown-cmd",
			wantErr: "unknown command",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := runScript(t, context.Background(), testEngine(), nil, nil, tt.line+"\n")
			if tt.wantErr == "" {
				if res.Err != nil {
					t.Fatalf("execute(%q): unexpected error %v (transcript: %s)", tt.line, res.Err, res.Transcript)
				}
				return
			}
			if !strings.Contains(res.Text(), tt.wantErr) {
				t.Fatalf("execute(%q): error = %v; want it to contain %q", tt.line, res.Err, tt.wantErr)
			}
		})
	}
}

// TestToleratedCancellationAttribution pins that a cancellation occurring
// during a '?'-prefixed command is reported at the command that was
// cancelled, not at the loop boundary: cancellation is not an expected
// failure, so the '?' prefix does not conceal it.
func TestToleratedCancellationAttribution(t *testing.T) {
	script := "? cancelsleep\necho after\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if want := "testscript.txt:1: cancelsleep: context canceled"; res.Text() != want {
		t.Fatalf("error = %v; want %q", res.Err, want)
	}
	if strings.Contains(res.Transcript, "after") {
		t.Errorf("execution should have stopped; transcript: %q", res.Transcript)
	}
}

// TestRegistryFreezesAtFirstExecution pins that registration is
// configuration: it works before the first Execute and reports an error
// afterwards, without leaking the rejected command into the registry.
func TestRegistryFreezesAtFirstExecution(t *testing.T) {
	e := NewEngine()
	if err := e.Register(
		"note",
		Command(CmdUsage{Summary: "note"}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			return nil, nil
		}}),
	); err != nil {
		t.Fatal(err)
	}

	res := runScript(t, context.Background(), e, nil, nil, "note\n")
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	err := e.Register(
		"late",
		Command(CmdUsage{Summary: "late"}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			return nil, nil
		}}),
	)
	if err == nil {
		t.Fatal("Register after Execute succeeded; want a freeze error")
	}
	if _, ok := e.Lookup("late"); ok {
		t.Error("the rejected command is visible in the registry")
	}
	if _, ok := e.Lookup("note"); !ok {
		t.Error("the registered command is missing from the registry")
	}
}

// TestRegistrySurvivesConcurrentExecution pins that a shared engine is safe
// against registration racing running scripts, and that the freeze lets
// racing registration fail cleanly.
func TestRegistrySurvivesConcurrentExecution(t *testing.T) {
	e := NewEngine()

	script := "echo hi\n"
	states := make([]*State, 4)
	for i := range states {
		s, err := NewState(context.Background(), t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		states[i] = s
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			_ = e.Register(
				fmt.Sprintf("cmd%d", i),
				Command(CmdUsage{Summary: "x"}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
					return nil, nil
				}}),
			)
		}(i)
		go func(s *State) {
			defer wg.Done()
			_ = e.Execute(s, "testscript.txt", bufio.NewReader(strings.NewReader(script)), io.Discard)
			_ = s.CloseAndWait(io.Discard)
		}(states[i])
	}
	wg.Wait()
}

// TestRootScopeSpansTheState pins that top-level invocations run in the
// state's root scope, that scopes opened at the top level chain to it, and
// that the root scope is disposed exactly once by CloseAndWait.
func TestRootScopeSpansTheState(t *testing.T) {
	e := testEngine()
	s, err := NewState(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}

	var topLevel, child *Scope
	cleaned := 0
	if err := s.root.OnCleanup(func(context.Context) error {
		cleaned++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = e.Register(
		"probe",
		Command(CmdUsage{Summary: "probe"}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			topLevel = inv.scope
			return nil, nil
		}}),
	)
	_ = e.Register(
		"inscope",
		Command(CmdUsage{Summary: "open a scope"}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			return nil, inv.InScope(func(sc *Scope) error {
				child = sc
				return nil
			})
		}}),
	)

	script := "probe\ninscope\n"
	if err := e.Execute(s, "testscript.txt", bufio.NewReader(strings.NewReader(script)), io.Discard); err != nil {
		t.Fatal(err)
	}

	if topLevel != s.root {
		t.Errorf("top-level invocation scope is %p; want the state's root scope %p", topLevel, s.root)
	}
	if child == nil || child.parent != s.root {
		t.Errorf("opened scope's parent = %p; want the root scope", child.parent)
	}
	if s.root.disposed {
		t.Error("the root scope was disposed before CloseAndWait")
	}
	if err := s.CloseAndWait(io.Discard); err != nil {
		t.Fatalf("close: %v", err)
	}
	if !s.root.disposed {
		t.Error("the root scope was not disposed by CloseAndWait")
	}
	if cleaned != 1 {
		t.Errorf("root cleanups ran %d times; want exactly once", cleaned)
	}
}

// TestDerivedContextCannotDetachFromParent pins that a derived context is a
// child of the caller's context: cancellation of the script state reaches a
// nested invocation regardless of its derivation.
func TestDerivedContextCannotDetachFromParent(t *testing.T) {
	e := testEngine()
	_ = e.Register("supervise", Command(
		CmdUsage{
			Summary: "invoke cancelsleep under a derived context",
		},
		Handlers{Foreground: func(inv *Invocation) (Task, error) {
			return nil, inv.Invoke(Call{
				Name: "cancelsleep",
				Derive: func(parent context.Context) (context.Context, context.CancelFunc) {
					return context.WithCancel(parent)
				},
			}).Err
		}},
	))

	res := runScript(t, context.Background(), e, nil, nil, "supervise\n")
	want := "testscript.txt:1: supervise: testscript.txt:1: cancelsleep: context canceled"
	if res.Text() != want {
		t.Fatalf("error = %v; want %q", res.Err, want)
	}
}

// TestDeriveMustReturnCancel pins that a derivation returning no cancel
// function is rejected outright.
func TestDeriveMustReturnCancel(t *testing.T) {
	e := testEngine()
	_ = e.Register("supervise", Command(
		CmdUsage{
			Summary: "derive without a cancel function",
		},
		Handlers{Foreground: func(inv *Invocation) (Task, error) {
			return nil, inv.Invoke(Call{
				Name: "cancelsleep",
				Derive: func(parent context.Context) (context.Context, context.CancelFunc) {
					return context.WithoutCancel(parent), nil
				},
			}).Err
		}},
	))

	res := runScript(t, context.Background(), e, nil, nil, "supervise\n")
	if !strings.Contains(res.Text(), "Derive must return a context and a cancel function") {
		t.Fatalf("error = %v; want the derivation contract error", res.Err)
	}
}

// cancelsleep returns an async command that cancels the state's context and
// then blocks until it observes the cancellation. Commands built from it make
// cancellation tests deterministic: there is no timer racing the dispatcher.
func cancelsleep() Cmd {
	return Command(
		CmdUsage{
			Summary: "cancel the script context, then block until cancelled",
		},
		Both(func(inv *Invocation) (Task, error) {
			inv.State.cancel()
			ctx := inv.Context()
			return func(context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	)
}

// hang returns an async command that blocks until the state's context is done
// and then reports its error, without cancelling anything itself.
func hang() Cmd {
	return Command(
		CmdUsage{Summary: "block until the script context is done"}, Both(func(inv *Invocation) (Task, error) {
			ctx := inv.Context()
			return func(context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}))
}

func TestCancellationInterruptsForegroundCommand(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "cancelsleep\n")
	if want := "testscript.txt:1: cancelsleep: context canceled"; res.Text() != want {
		t.Fatalf("error = %v; want %q", res.Err, want)
	}
}

func TestDeadlineInterruptsForegroundCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	e := testEngine()
	_ = e.Register("hang", hang())
	res := runScript(t, ctx, e, nil, nil, "hang\n")
	if res.Err == nil || !errors.Is(res.Err, context.DeadlineExceeded) {
		t.Fatalf("error = %v; want DeadlineExceeded", res.Err)
	}
}

func TestCancellationBeforeFirstCommand(t *testing.T) {
	// The cancellation is reported before any command runs, at line 0.
	res := runScript(t, canceledContext(), testEngine(), nil, nil, "echo hi\n")
	if res.Text() != "testscript.txt:0: context canceled" {
		t.Fatalf("error = %v; want testscript.txt:0: context canceled", res.Err)
	}
	if strings.Contains(res.Transcript, "hi") {
		t.Errorf("no command should have run; transcript: %q", res.Transcript)
	}
}

func TestBackgroundCommandsAreJoinedByWait(t *testing.T) {
	script := "sleep 0.05s &\necho foreground\nwait\n"
	want := "> sleep 0.05s &\n[background <anonymous> started]\n> echo foreground\n[stdout]\nforeground\n> wait\n[background <anonymous> completed] pass (ELAPSED)\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != want {
		t.Errorf("transcript:\n got:\n%s\nwant:\n%s", res.Transcript, want)
	}
	if res.State.Stdout() != "" || res.State.Stderr() != "" {
		t.Errorf("buffers after wait = (%q, %q); want empty", res.State.Stdout(), res.State.Stderr())
	}
}

func TestBackgroundJoinCollectsOutputInStartOrder(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	script := "[exec:sh] exec sh -c 'echo one' &\n[exec:sh] exec sh -c 'echo two' &\n[exec:sh] wait\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if want := "one\ntwo\n"; res.State.Stdout() != want {
		t.Errorf("stdout buffer = %q; want %q", res.State.Stdout(), want)
	}
	want := "[background <anonymous> completed] pass (ELAPSED)\n[stdout]\none\n[background <anonymous> completed] pass (ELAPSED)\n[stdout]\ntwo\n"
	if !strings.Contains(res.Transcript, want) {
		t.Errorf("transcript:\n%s\nwant it to contain:\n%s", res.Transcript, want)
	}
}

func TestBackgroundFailureIsReportedByWait(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	script := "[exec:sh] exec sh -c 'exit 7' &\n[exec:sh] wait\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	want := `testscript.txt:2: wait: testscript.txt:1: exec sh -c 'exit 7': exit status 7`
	if res.Text() != want {
		t.Fatalf("error = %v; want %q", res.Err, want)
	}
}

// TestWaitOutcomeIsTerminal pins that the wait command's aggregate report of
// unexpected background outcomes cannot be absorbed by an expectation, no
// matter how the individual failures were classified.
func TestWaitOutcomeIsTerminal(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	tests := []struct {
		name     string
		waitLine string
		wantErr  string
	}{
		{
			name:     "negated wait cannot conceal one failed background command",
			waitLine: "! wait",
			wantErr:  "exit status 7",
		},
		{
			name:     "tolerated wait cannot conceal one failed background command",
			waitLine: "? wait",
			wantErr:  "exit status 7",
		},
		{
			name:     "negated wait with no failures is unexpected success",
			waitLine: "! wait",
			wantErr:  "unexpected success",
		},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			background := ""
			if i < 2 {
				background = "[exec:sh] exec sh -c 'exit 7' &\n"
			} else {
				background = "[exec:sh] exec sh -c 'exit 0' &\n"
			}
			script := background + "[exec:sh] " + tt.waitLine + "\n"
			res := runScript(t, context.Background(), testEngine(), nil, nil, script)
			if !strings.Contains(res.Text(), tt.wantErr) {
				t.Fatalf("error = %v; want it to contain %q", res.Err, tt.wantErr)
			}
		})
	}
}

func TestBackgroundStartClearsBuffers(t *testing.T) {
	// A sleep that cannot complete in the test's lifetime makes the
	// CloseAndWait outcome deterministic: the command is always cancelled,
	// never finished.
	script := "echo hi\nsleep 60s &\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.State.Stdout() != "" {
		t.Errorf("stdout buffer after background start = %q; want empty", res.State.Stdout())
	}
	// The pending background command is cancelled by the close and its
	// outcome is reported.
	closeErr := res.State.CloseAndWait(io.Discard)
	if closeErr == nil || !strings.Contains(closeErr.Error(), "sleep 60s: context canceled") {
		t.Fatalf("close: %v; want sleep 60s: context canceled", closeErr)
	}
}

func TestNonAsyncCommandCannotBeBackground(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "echo hi &\n")
	want := "testscript.txt:1: echo hi: command cannot be run in background"
	if res.Text() != want {
		t.Fatalf("error = %v; want %q", res.Err, want)
	}
}

func TestCloseAndWaitReapsPendingBackgroundCommands(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "sleep 60s &\n")
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	var closeLog bytes.Buffer
	closeErr := res.State.CloseAndWait(&closeLog)
	want := "testscript.txt:1: sleep 60s: context canceled"
	if closeErr == nil || closeErr.Error() != want {
		t.Fatalf("CloseAndWait: %v; want %q", closeErr, want)
	}
	if want := "[background <anonymous> completed] fail (ELAPSED)\n[context canceled]\n"; testElapsed.ReplaceAllString(
		closeLog.String(),
		"(ELAPSED)",
	) != want {
		t.Errorf("close log = %q; want %q", closeLog.String(), want)
	}
	if !strings.Contains(res.Transcript, "> sleep 60s &") {
		t.Errorf("transcript: %q", res.Transcript)
	}
}

func TestRegexpArgsEndToEnd(t *testing.T) {
	script := `grep -count=1 $PAT data.txt
! grep -count=2 $PAT data.txt
grep -count=2 a.c data.txt
echo a.c
stdout -count=1 $PAT
grep -q $PAT data.txt
`
	files := map[string]string{"data.txt": "abc\na.c\n"}
	res := runScript(
		t,
		context.Background(),
		testEngine(),
		[]string{"PATH=" + os.Getenv("PATH"), "PAT=a.c"},
		files,
		script,
	)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
}

// TestCommandErrorFields pins the diagnostic frame of a failing command.
func TestCommandErrorFields(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "cat missing.txt\n")
	var cmdErr *CommandError
	if !errors.As(res.Err, &cmdErr) {
		t.Fatalf("error = %v (%T); want *CommandError", res.Err, res.Err)
	}
	if cmdErr.File != "testscript.txt" || cmdErr.Line != 1 || cmdErr.Op != "cat" {
		t.Errorf("frame = %v; want testscript.txt:1 cat", cmdErr)
	}
	if len(cmdErr.Args) != 1 || cmdErr.Args[0] != "missing.txt" {
		t.Errorf("args = %q; want [missing.txt]", cmdErr.Args)
	}
	want := "testscript.txt:1: cat missing.txt: open $WORK/missing.txt: no such file or directory"
	if res.Text() != want {
		t.Errorf("error text = %v; want %q", res.Err, want)
	}
}

// TestParseErrorFollowsEarlierStatements pins lazy parsing: a parse error on
// line N is reported only after lines 1..N-1 have executed.
func TestParseErrorFollowsEarlierStatements(t *testing.T) {
	script := "echo ok\n'oops\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Text() != "testscript.txt:2: unterminated quoted argument" {
		t.Fatalf("error = %v; want testscript.txt:2: unterminated quoted argument", res.Err)
	}
	if !strings.Contains(res.Transcript, "> echo ok") {
		t.Errorf("earlier statements should have executed; transcript: %q", res.Transcript)
	}
}

// TestHelpUnknownCommand pins that 'help' with an unknown command name fails
// with a usage error instead of dereferencing a nil command.
func TestHelpUnknownCommand(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "help nosuchcmd\n")
	if res.Text() != `testscript.txt:1: help nosuchcmd: unknown command "nosuchcmd"` {
		t.Fatalf("error = %v", res.Err)
	}
	if !errors.Is(res.Err, ErrUsage) {
		t.Errorf("error %v is not classified as a usage error", res.Err)
	}
}

// TestHelpUnknownCondition pins that 'help' with an unknown condition name
// fails instead of succeeding silently.
func TestHelpUnknownCondition(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "help '[nosuch]'\n")
	if res.Text() != `testscript.txt:1: help [nosuch]: unknown condition "nosuch"` {
		t.Fatalf("error = %v", res.Err)
	}
}

func TestHelpListsCommands(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "help grep\n")
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if !strings.Contains(res.Transcript, "grep [-count=N] [-q] 'pattern'") {
		t.Errorf("transcript: %q", res.Transcript)
	}
}
