// Composition tests for the built-in capture command, driven through the
// public surface: output preservation, exact newline handling, environment
// and scope semantics, background interaction, and the usage contract.

package testscript_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"git.tatikoma.dev/corpix/testscript"
)

// emitter returns a command whose task reports the given streams. Both
// execution modes share it, so the command can also be started in the
// background and collected by wait.
func emitter(stdout, stderr string) testscript.Cmd {
	return testscript.Command(
		testscript.CmdUsage{
			Summary: "emit the given output",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				return stdout, stderr, nil
			}, nil
		}),
	)
}

func TestCaptureStdoutAndStderr(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emit", emitter("hello\n", "diag\n"))
	h.run(t, "emit\ncapture OUT\ncapture OUT2\ncapture --stderr ERR\n")

	if v, ok := h.state.LookupEnv("OUT"); !ok || v != "hello" {
		t.Errorf("OUT = %q, %v; want %q", v, ok, "hello")
	}
	if v, ok := h.state.LookupEnv("OUT2"); !ok || v != "hello" {
		t.Errorf("OUT2 = %q, %v; want the same value as OUT", v, ok)
	}
	if v, ok := h.state.LookupEnv("ERR"); !ok || v != "diag" {
		t.Errorf("ERR = %q, %v; want %q", v, ok, "diag")
	}
	// Neither captured stream was consumed or replaced.
	if got, want := h.state.Stdout(), "hello\n"; got != want {
		t.Errorf("stdout buffer = %q; want %q", got, want)
	}
	if got, want := h.state.Stderr(), "diag\n"; got != want {
		t.Errorf("stderr buffer = %q; want %q", got, want)
	}
}

// TestCaptureWhitespaceTable pins the exact newline handling for every case
// of the documented table: default removes exactly one trailing LF, --raw
// keeps the captured text, and every other byte is preserved.
func TestCaptureWhitespaceTable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		wantDef string
		wantRaw string
	}{
		{"empty", "", "", ""},
		{"bare", "hello", "hello", "hello"},
		{"one trailing LF", "hello\n", "hello", "hello\n"},
		{"two trailing LFs", "hello\n\n", "hello\n", "hello\n\n"},
		{"padded", " hello \n", " hello ", " hello \n"},
		{"internal newline", "a\nb\n", "a\nb", "a\nb\n"},
		{"CRLF", "hello\r\n", "hello\r", "hello\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, context.Background(), nil, nil)
			mustRegister(t, h, "emit", emitter(tc.input, ""))
			h.run(t, "emit\ncapture DEF\ncapture --raw RAWV\n")
			if v, ok := h.state.LookupEnv("DEF"); !ok || v != tc.wantDef {
				t.Errorf("DEF = %q, %v; want %q", v, ok, tc.wantDef)
			}
			if v, ok := h.state.LookupEnv("RAWV"); !ok || v != tc.wantRaw {
				t.Errorf("RAWV = %q, %v; want %q", v, ok, tc.wantRaw)
			}
		})
	}
}

func TestCaptureOptionOrder(t *testing.T) {
	for _, order := range []string{"--stderr --raw", "--raw --stderr"} {
		t.Run(order, func(t *testing.T) {
			h := newHarness(t, context.Background(), nil, nil)
			mustRegister(t, h, "emit", emitter("out\n", "err\n"))
			h.run(t, "emit\ncapture "+order+" BOTH\n")
			if v, ok := h.state.LookupEnv("BOTH"); !ok || v != "err\n" {
				t.Errorf("BOTH = %q, %v; want the raw captured stderr", v, ok)
			}
		})
	}

	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emit", emitter("out\n", "err\n"))
	h.run(t, "emit\ncapture --stderr E\ncapture S\n")
	if v, _ := h.state.LookupEnv("E"); v != "err" {
		t.Errorf("E = %q; want %q", v, "err")
	}
	if v, _ := h.state.LookupEnv("S"); v != "out" {
		t.Errorf("S = %q; want %q", v, "out")
	}
}

// TestCaptureEmptyOutput pins that capturing empty output assigns an empty
// string: it does not unset the variable, preserve its previous value, or
// fail.
func TestCaptureEmptyOutput(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emit", emitter("", ""))
	mustRegister(t, h, "loud", emitter("data\n", ""))
	h.run(t, "capture FRESH\n")
	if v, ok := h.state.LookupEnv("FRESH"); !ok || v != "" {
		t.Fatalf("FRESH = %q, %v; want an assigned empty value", v, ok)
	}

	h.run(t, "env EMPTY=old\nemit\ncapture EMPTY\n")
	if v, ok := h.state.LookupEnv("EMPTY"); !ok || v != "" {
		t.Fatalf("EMPTY = %q, %v; want an assigned empty value", v, ok)
	}
	if !slices.Contains(h.state.Environ(), "EMPTY=") {
		t.Errorf("Environ = %q; want EMPTY set to the empty value", h.state.Environ())
	}
	h.run(t, "env EMPTY\nstdout '^EMPTY=$'\n")

	// An empty stderr assigns the empty value even when the captured stdout
	// holds data, and the stdout stays intact.
	h.run(t, "loud\ncapture --stderr QUIET\n")
	if v, ok := h.state.LookupEnv("QUIET"); !ok || v != "" {
		t.Errorf("QUIET = %q, %v; want the empty stderr assigned", v, ok)
	}
	if got, want := h.state.Stdout(), "data\n"; got != want {
		t.Errorf("stdout buffer = %q; want %q", got, want)
	}
}

func TestCaptureOverwritesVariable(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emit", emitter("new\n", ""))
	h.run(t, `env VALUE=old
emit
capture VALUE
env VALUE
stdout '^VALUE=new$'
`)
	if v, _ := h.state.LookupEnv("VALUE"); v != "new" {
		t.Errorf("VALUE = %q; want %q", v, "new")
	}
}

// TestCapturePreservesStreamsAndTranscript pins that capture emits nothing
// of its own: the transcript carries the statement line only, the captured
// streams appear exactly once, and no captured value is duplicated.
func TestCapturePreservesStreamsAndTranscript(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emit", emitter("hello\n", "diag\n"))
	transcript := h.run(t, `emit
capture A
capture B
capture --stderr C
stdout 'hello'
`)
	want := `> emit
[stdout]
hello
[stderr]
diag
> capture A
> capture B
> capture --stderr C
> stdout 'hello'
matched: hello
`
	if transcript != want {
		t.Fatalf("transcript:\n got:\n%s\nwant:\n%s", transcript, want)
	}
}

// TestCaptureNULRejected pins that a captured value containing a NUL byte is
// an operation failure that leaves the destination and both streams
// unchanged, and that negation and tolerance treat it as an ordinary
// operation failure.
func TestCaptureNULRejected(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emit", emitter("bad\x00value\n", ""))
	h.run(t, `env KEEP=before
emit
! capture BAD
? capture TOLERATED
! capture KEEP
? capture KEEP
`)
	if _, ok := h.state.LookupEnv("BAD"); ok {
		t.Error("BAD is set; want the destination unchanged on failure")
	}
	if _, ok := h.state.LookupEnv("TOLERATED"); ok {
		t.Error("TOLERATED is set; want the tolerated failure to leave it unset")
	}
	if v, _ := h.state.LookupEnv("KEEP"); v != "before" {
		t.Errorf("KEEP = %q; want the existing destination unchanged on failure", v)
	}
	if got, want := h.state.Stdout(), "bad\x00value\n"; got != want {
		t.Errorf("stdout buffer = %q; want %q", got, want)
	}

	err := h.runErr(t, "emit\ncapture BAD\n")
	if !errors.Is(err, testscript.ErrOperation) || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("error = %v; want a classified operation failure naming the NUL byte", err)
	}

	errH := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, errH, "emiterr", emitter("", "\x00"))
	err = errH.runErr(t, "emiterr\ncapture --stderr BERR\n")
	if !errors.Is(err, testscript.ErrOperation) || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("error = %v; want the stderr NUL rejected as an operation failure", err)
	}
}

// TestCaptureExpansionIsData pins that a captured value is data: expanding it
// into an argument introduces no word splitting, no extra arguments, no
// recursive expansion, and no reinterpretation of quotes, operation
// references, or block syntax.
func TestCaptureExpansionIsData(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	value := "a b 'q' \"d\" $D $$ \n*ref &job do end # tail"
	mustRegister(t, h, "emit", emitter(value+"\n", ""))
	// onearg records the argument count and each argument exactly, so a
	// spurious split or a second argument cannot hide behind a join.
	mustRegister(t, h, "onearg", testscript.Command(
		testscript.CmdUsage{
			Summary: "record its arguments",
			Args:    "arg...",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog(fmt.Sprintf("%d %q", len(inv.Args), inv.Args))
			return nil, nil
		}},
	))
	h.run(t, "env D=RECURSED\nemit\ncapture V\nonearg $V\nonearg '$V'\n")

	want := []string{
		// One argument, byte-identical to the captured value: the embedded
		// $D stays data even though D is set.
		fmt.Sprintf("1 %q", []string{value}),
		// The quoted reference stayed literal.
		fmt.Sprintf("1 %q", []string{"$V"}),
	}
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestCaptureScopeSemantics pins that a capture inside a nested block writes
// the ordinary environment: the value stays visible after the scope ends and
// is not restored.
func TestCaptureScopeSemantics(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emit", emitter("inner\n", ""))
	mustRegister(t, h, "box", testscript.Command(
		testscript.CmdUsage{Summary: "run the block in a scope", Block: "<action...>"},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InvokeScopedBlock(nil).Err
		}}))
	h.run(t, `env VALUE=before
emit
box do
    capture VALUE
end
note $VALUE
`)
	if v, ok := h.state.LookupEnv("VALUE"); !ok || v != "inner" {
		t.Errorf("VALUE = %q, %v; want the captured value after the scope", v, ok)
	}
	if want := []string{"inner"}; !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

func TestCaptureStateIsolation(t *testing.T) {
	h1 := newHarness(t, context.Background(), nil, nil)
	h2 := newHarness(t, context.Background(), nil, nil)
	h1.run(t, "echo one\ncapture V\n")
	h2.run(t, "echo two\n")
	if v, ok := h2.state.LookupEnv("V"); ok {
		t.Errorf("V = %q in the second state; want the script states isolated", v)
	}
	if v, _ := h1.state.LookupEnv("V"); v != "one" {
		t.Errorf("V = %q in the first state; want %q", v, "one")
	}
}

func TestCaptureSubprocessInheritance(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	h := newHarness(t, context.Background(), nil, nil)
	h.run(t, `echo payload
capture VALUE
env VALUE
stdout '^VALUE=payload$'
exec sh -c 'printf %s "$VALUE"'
stdout '^payload$'
`)
}

// TestCaptureAfterBackgroundCollection pins that a collected background
// operation's output lands in the script capture, from where capture picks
// it up.
func TestCaptureAfterBackgroundCollection(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "emit", emitter("collected\n", ""))
	h.run(t, "emit &job\nwait *job\ncapture GOT\n")
	if v, ok := h.state.LookupEnv("GOT"); !ok || v != "collected" {
		t.Fatalf("GOT = %q, %v; want the collected output", v, ok)
	}

	anon := newOperationHarness(t)
	mustRegister(t, anon, "emit", emitter("collected\n", ""))
	anon.run(t, "emit &\nwait\ncapture GOT\n")
	if v, ok := anon.state.LookupEnv("GOT"); !ok || v != "collected" {
		t.Fatalf("GOT = %q, %v; want the aggregate wait's collected output", v, ok)
	}
}

// TestCaptureBeforeCollection pins that capture observes the current script
// capture, not an operation's result: an operation that has completed but has
// not been collected is invisible to it, and the capture does not collect the
// operation.
func TestCaptureBeforeCollection(t *testing.T) {
	h := newOperationHarness(t)
	started := make(chan struct{})
	release := make(chan struct{})
	mustRegister(t, h, "held", testscript.Command(
		testscript.CmdUsage{
			Summary: "emit output once released",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				close(started)
				<-release
				return "late\n", "", nil
			}, nil
		}),
	))
	// joinop blocks until the named operation has fully completed, so the
	// capture below runs after engine-level completion, not merely after the
	// task body returned.
	mustRegister(t, h, "joinop", testscript.Command(
		testscript.CmdUsage{
			Summary: "join the named operation",
			Args:    "name",
		},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			op, ok := inv.Operation(inv.Args[0])
			if !ok {
				return fmt.Errorf("unknown operation %q", inv.Args[0])
			}
			ctx := inv.Context()
			select {
			case <-op.Done():
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})},
	))

	var log bytes.Buffer
	run := func(script string) {
		t.Helper()
		if err := h.engine.Execute(
			h.state,
			"testscript.txt",
			bufio.NewReader(strings.NewReader(script)),
			&log,
		); err != nil {
			t.Fatalf("execute %q: %v", script, err)
		}
	}
	run("held &op\n")
	<-started
	close(release)
	run("joinop op\n")

	// The operation has completed but has not been collected: the background
	// start cleared the buffers and nothing refilled them.
	run("capture EARLY\n")
	if v, ok := h.state.LookupEnv("EARLY"); !ok || v != "" {
		t.Fatalf("EARLY = %q, %v; want the current (empty) capture", v, ok)
	}
	if got := h.state.Stdout(); got != "" {
		t.Errorf("stdout buffer = %q; want it untouched by the capture", got)
	}

	// The capture did not collect the operation: the teardown joins it.
	closeErr := h.state.CloseAndWait(&log)
	if closeErr != nil {
		t.Fatalf("close: %v", closeErr)
	}
	if !strings.Contains(log.String(), "[background op completed] pass") {
		t.Errorf("log:\n%s\nwant the uncollected operation collected by the teardown", log.String())
	}
}

// TestCaptureUsage pins the usage contract: every malformed invocation is a
// terminal usage failure, background execution is rejected before any side
// effect, and no expectation absorbs it.
func TestCaptureUsage(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"missing name", "capture\n"},
		{"missing name after options", "capture --stderr --raw\n"},
		{"digit-leading name", "capture 1BAD\n"},
		{"hyphenated name", "capture BAD-NAME\n"},
		{"empty name", "capture ''\n"},
		{"slash name", "capture /\n"},
		{"colon name", "capture :\n"},
		{"unknown long option", "capture --bogus V\n"},
		{"unknown short option", "capture -r V\n"},
		{"repeated --stderr", "capture --stderr --stderr V\n"},
		{"repeated --raw", "capture --raw --raw V\n"},
		{"inline option value", "capture --raw=true V\n"},
		{"terminator", "capture -- V\n"},
		{"dash", "capture - V\n"},
		{"surplus argument", "capture A B\n"},
		{"option after name", "capture V --raw\n"},
		{"background anonymous", "capture V &\n"},
		{"background named", "capture V &result\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newOperationHarness(t)
			err := h.runErr(t, tc.script)
			if !errors.Is(err, testscript.ErrUsage) {
				t.Fatalf("error = %v; want a terminal usage failure", err)
			}
			if tc.name == "background anonymous" || tc.name == "background named" {
				if _, ok := h.state.LookupEnv("V"); ok {
					t.Error("V is set; want the background rejection before any side effect")
				}
			}
		})
	}

	// Usage errors are terminal: negation and tolerance do not absorb them.
	for _, script := range []string{"! capture\n", "? capture\n", "! capture V &\n"} {
		h := newOperationHarness(t)
		err := h.runErr(t, script)
		if !errors.Is(err, testscript.ErrUsage) {
			t.Errorf("%q: error = %v; want the usage failure reported under the expectation", script, err)
		}
	}

	// A block supplied to capture is rejected before the command runs.
	h := newOperationHarness(t)
	err := h.runErr(t, "capture V do\nend\n")
	if !strings.Contains(err.Error(), "command does not accept a block") {
		t.Errorf("error = %v; want the block rejection", err)
	}
}

// TestCaptureUnderCaptureOutput pins the engine integration: capture inside a
// captured nested execution preserves the enclosing output instead of
// replacing it, and contributes nothing to the capture.
func TestCaptureUnderCaptureOutput(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emit", emitter("hello\n", "diag\n"))
	mustRegister(t, h, "wrapcap", testscript.Command(
		testscript.CmdUsage{
			Summary: "capture inside an output capture",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(
				testscript.Call{
					Name:          "capture",
					Args:          []testscript.Arg{testscript.Literal("INSIDE")},
					CaptureOutput: true,
				},
			)
			if res.Err != nil {
				return nil, res.Err
			}
			if res.Stdout != "" || res.Stderr != "" {
				return nil, fmt.Errorf("capture emitted output: %q, %q", res.Stdout, res.Stderr)
			}
			return nil, nil
		}},
	))
	h.run(t, "emit\nwrapcap\n")
	if v, ok := h.state.LookupEnv("INSIDE"); !ok || v != "hello" {
		t.Errorf("INSIDE = %q, %v; want the captured stdout", v, ok)
	}
	if got, want := h.state.Stdout(), "hello\n"; got != want {
		t.Errorf("stdout buffer = %q; want %q", got, want)
	}
	if got, want := h.state.Stderr(), "diag\n"; got != want {
		t.Errorf("stderr buffer = %q; want %q", got, want)
	}
}

func TestCaptureHelp(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	transcript := h.run(t, "help capture\n")
	if !strings.Contains(transcript, "capture [--stderr] [--raw] NAME") {
		t.Errorf("transcript:\n%s\nwant the capture usage", transcript)
	}
	if !strings.Contains(transcript, "store the captured output in an environment variable") {
		t.Errorf("transcript:\n%s\nwant the capture summary", transcript)
	}
}
