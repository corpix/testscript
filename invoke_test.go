// Composition tests driven from outside the engine package: synthetic
// commands that exercise only the public extension surface, most notably a
// modifier that invokes other registered commands without knowing their
// implementation.

package testscript_test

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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"git.tatikoma.dev/corpix/testscript"
)

var errBoom = errors.New("boom")

// harness wires an engine, a fresh state, and synthetic commands, and runs
// scripts against them.
type harness struct {
	engine *testscript.Engine
	state  *testscript.State
	dir    string
	log    []string

	logMu sync.Mutex
}

// appendLog records an entry from any goroutine: command handlers run on the
// engine goroutine, but their tasks and cleanups may not.
func (h *harness) appendLog(entry string) {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	h.log = append(h.log, entry)
}

func newHarness(t *testing.T, ctx context.Context, env []string, files map[string]string) *harness {
	t.Helper()
	if env == nil {
		env = []string{"PATH=" + os.Getenv("PATH")}
	}
	h := &harness{engine: testscript.NewEngine()}
	for name, impl := range map[string]testscript.Cmd{
		"note":       h.noteCmd(),
		"boom":       failCmd(errBoom),
		"opfail":     failCmd(testscript.OperationFailed(errBoom)),
		"assertfail": failCmd(testscript.Assertion(errBoom)),
		"usage":      failCmd(testscript.ErrUsage),
		"recurse":    recurseCmd(),
		"modifier":   &modifierCmd{h: h},
	} {
		if err := h.engine.Register(name, impl); err != nil {
			t.Fatal(err)
		}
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
	h.dir = dir

	s, err := testscript.NewState(ctx, dir, env)
	if err != nil {
		t.Fatal(err)
	}
	h.state = s
	return h
}

// mustRegister registers a command before the engine starts executing;
// registration is configuration and cannot fail here.
func mustRegister(t *testing.T, h *harness, name string, cmd testscript.Cmd) {
	t.Helper()
	if err := h.engine.Register(name, cmd); err != nil {
		t.Fatal(err)
	}
}

// run executes a script and returns the transcript with the work directory
// collapsed to "$WORK".
func (h *harness) run(t *testing.T, script string) string {
	t.Helper()
	var log bytes.Buffer
	err := h.engine.Execute(h.state, "testscript.txt", bufio.NewReader(strings.NewReader(script)), &log)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	return strings.ReplaceAll(log.String(), h.dir, "$WORK")
}

// runErr executes a script that must fail and returns Execute's error.
func (h *harness) runErr(t *testing.T, script string) error {
	t.Helper()
	var log bytes.Buffer
	err := h.engine.Execute(h.state, "testscript.txt", bufio.NewReader(strings.NewReader(script)), &log)
	if err == nil {
		t.Fatalf("script unexpectedly succeeded:\n%s", log.String())
	}
	if err := h.state.CloseAndWait(io.Discard); err != nil {
		t.Fatalf("close: %v", err)
	}
	return err
}

// noteCmd records its arguments; it proves a handler can observe execution
// order across nested invocations.
func (h *harness) noteCmd() testscript.Cmd {
	return testscript.Command(
		testscript.CmdUsage{
			Summary: "record the arguments",
			Args:    "what...",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.log = append(h.log, strings.Join(inv.Args, " "))
			return nil, nil
		}},
	)
}

// failCmd always fails with the given error.
func failCmd(err error) testscript.Cmd {
	return testscript.Command(
		testscript.CmdUsage{
			Summary: "fail",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, err
		}},
	)
}

// recurseCmd invokes itself count-1 times through the public invocation
// mechanism.
func recurseCmd() testscript.Cmd {
	return testscript.Command(
		testscript.CmdUsage{
			Summary: "recurse",
			Args:    "count",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			n, err := strconv.Atoi(inv.Args[0])
			if err != nil {
				return nil, testscript.Usage(err)
			}
			if n <= 1 {
				return nil, nil
			}
			return nil, inv.Invoke(testscript.Call{
				Name: "recurse",
				Args: []testscript.Arg{testscript.Literal(strconv.Itoa(n - 1))},
			}).Err
		}},
	)
}

// modifierCmd invokes another registered command without knowing its
// implementation:
//
//	modifier <ignored> <name> [arg...]
//
// It forwards its raw argument fragments, so the invoked command's own
// expansion rules — including RegexpArgs — apply.
type modifierCmd struct {
	h *harness
}

func (m *modifierCmd) Handlers() testscript.Handlers {
	return testscript.Handlers{Foreground: m.Run, Background: m.Run}
}

func (m *modifierCmd) Usage() *testscript.CmdUsage {
	return &testscript.CmdUsage{Summary: "invoke another command", Args: "<ignored> <name> [arg...]"}
}

func (m *modifierCmd) Run(inv *testscript.Invocation) (testscript.Task, error) {
	if len(inv.Args) < 2 {
		return nil, testscript.ErrUsage
	}
	m.h.log = append(m.h.log, "modifier "+strings.Join(inv.Args, " "))
	return nil, inv.Invoke(testscript.Call{Name: inv.Args[1], Args: inv.Raw[2:]}).Err
}

func TestModifierInvokesCommand(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	h.run(t, "modifier x note hello world\n")
	want := []string{"modifier x note hello world", "hello world"}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

func TestNestedModifiers(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	h.run(t, "modifier first modifier second note deep\n")
	// Each note receives only its own forwarded arguments.
	want := []string{
		"modifier first modifier second note deep",
		"modifier second note deep",
		"deep",
	}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestArgumentFidelity pins that the invoked command's expansion rules apply
// to forwarded fragments, and only there: the modifier must not expand
// prematurely, and the dispatcher must not expand twice.
func TestArgumentFidelity(t *testing.T) {
	t.Run("regexp arguments stay quoted", func(t *testing.T) {
		h := newHarness(t, context.Background(),
			[]string{"PATH=" + os.Getenv("PATH"), "PAT=a.c"},
			map[string]string{"data.txt": "abc\na.c\n"})
		// $PAT expands to a\.c for grep (RegexpArgs), so only the literal
		// "a.c" line matches. A prematurely or doubly expanded argument would
		// match "abc" too and turn -count=2 into a success.
		h.run(t, "modifier x grep -count=1 $PAT data.txt\n! modifier x grep -count=2 $PAT data.txt\n")
	})

	t.Run("quoted fragments are not expanded", func(t *testing.T) {
		h := newHarness(t, context.Background(), []string{"PATH=" + os.Getenv("PATH"), "VALUE=secret"}, nil)
		h.run(t, "modifier x echo '$VALUE'\n")
		if got, want := h.state.Stdout(), "$VALUE\n"; got != want {
			t.Errorf("stdout = %q; want %q", got, want)
		}
	})

	t.Run("expansion happens exactly once", func(t *testing.T) {
		// A=$B expands to the literal text "$B"; a second expansion would
		// turn it into "secret".
		h := newHarness(t, context.Background(), []string{"PATH=" + os.Getenv("PATH"), "A=$B", "B=secret"}, nil)
		h.run(t, "modifier x echo $A\n")
		if got, want := h.state.Stdout(), "$B\n"; got != want {
			t.Errorf("stdout = %q; want %q", got, want)
		}
	})
}

func TestNegationThroughModifier(t *testing.T) {
	tests := []struct {
		name    string
		line    string
		wantErr string // "" when the line must pass
	}{
		{name: "negated operation failure passes", line: "! modifier x opfail"},
		{name: "negated assertion failure passes", line: "! modifier x assertfail"},
		{name: "unclassified failure under negation fails", line: "! modifier x boom", wantErr: "boom"},
		{name: "usage error under negation fails", line: "! modifier x usage", wantErr: "invalid usage"},
		{
			name:    "unknown command under negation fails",
			line:    "! modifier x no-such-command",
			wantErr: "unknown command",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, context.Background(), nil, nil)
			if tt.wantErr == "" {
				h.run(t, tt.line+"\n")
				return
			}
			err := h.runErr(t, tt.line+"\n")
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v; want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestNestedDiagnosticsAndClassification(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	err := h.runErr(t, "modifier x boom\n")
	want := "testscript.txt:1: modifier x boom: testscript.txt:1: boom: boom"
	if err.Error() != want {
		t.Fatalf("error = %v; want %q", err, want)
	}

	// A classified failure forwarded through the modifier keeps its
	// classification.
	h = newHarness(t, context.Background(), nil, nil)
	err = h.runErr(t, "modifier x opfail\n")
	if !errors.Is(err, testscript.ErrOperation) || !errors.Is(err, errBoom) {
		t.Errorf("error = %v; want it to match ErrOperation and the original error", err)
	}
}

func TestStateMutationsPersistAcrossNestedInvocations(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	h.run(t, "modifier x env FOO=bar\nenv FOO\n")
	if got := h.state.Stdout(); got != "FOO=bar\n" {
		t.Fatalf("stdout = %q; want FOO=bar", got)
	}
}

func TestOutputPropagationFromNestedInvocation(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	// The modifier itself produces no output, so the nested command's output
	// is what the script sees.
	h.run(t, "modifier x echo hi\nstdout 'hi'\n")
}

func TestInvocationDepth(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	h.run(t, "recurse 50\n") // legitimate recursion is fine

	err := h.runErr(t, "recurse 500\n")
	if !strings.Contains(err.Error(), "nested too deeply") {
		t.Fatalf("error = %v; want a depth error", err)
	}
	if len(err.Error()) > 8192 {
		t.Errorf("depth error text is %d bytes; want it bounded", len(err.Error()))
	}
}

func TestHandlerRunsOnCallingGoroutineAndThread(t *testing.T) {
	goroutineID := func() string {
		buf := make([]byte, 64)
		n := runtime.Stack(buf, false)
		return strings.Fields(string(buf[:n]))[1]
	}

	var leafGID, modifierGID string
	h := newHarness(t, context.Background(), nil, nil)
	if err := h.engine.Register("leaf", testscript.Command(
		testscript.CmdUsage{
			Summary: "record the goroutine",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			leafGID = goroutineID()
			return nil, nil
		}},
	)); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Register("gidmod", testscript.Command(
		testscript.CmdUsage{
			Summary: "invoke leaf",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			modifierGID = goroutineID()
			return nil, inv.Invoke(testscript.Call{Name: "leaf"}).Err
		}},
	)); err != nil {
		t.Fatal(err)
	}

	// Locking the test goroutine to its OS thread makes "same goroutine"
	// imply "same OS thread".
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	want := goroutineID()

	h.run(t, "leaf\ngidmod\n")

	if leafGID != want || modifierGID != want {
		t.Errorf("handler goroutines: leaf=%s modifier=%s caller=%s", leafGID, modifierGID, want)
	}
}

func TestEngineSharedAcrossConcurrentExecutions(t *testing.T) {
	engine := testscript.NewEngine()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := testscript.NewState(context.Background(), t.TempDir(), nil)
			if err != nil {
				t.Error(err)
				return
			}
			scriptText := "echo hi\nstdout 'hi'\n"
			if err := engine.Execute(
				s,
				"testscript.txt",
				bufio.NewReader(strings.NewReader(scriptText)),
				io.Discard,
			); err != nil {
				t.Error(err)
			}
			if err := s.CloseAndWait(io.Discard); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

// TestRetainedFrameInvocationStaysBounded pins that the invocation depth bound
// lives on the state, not on the frames: unbounded recursion driven through a
// single retained depth-0 frame is cut off by the dispatcher instead of
// overflowing the stack.
func TestRetainedFrameInvocationStaysBounded(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)

	var frame *testscript.Invocation
	var calls int
	mustRegister(t, h, "capture", testscript.Command(
		testscript.CmdUsage{
			Summary: "retain the invocation",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			frame = inv
			return nil, nil
		}},
	))
	mustRegister(t, h, "self", testscript.Command(
		testscript.CmdUsage{
			Summary: "invoke self through the retained frame",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			calls++
			return nil, frame.Invoke(testscript.Call{Name: "self"}).Err
		}},
	))
	h.run(t, "capture\n")

	err := frame.Invoke(testscript.Call{Name: "self"}).Err
	if err == nil || !strings.Contains(err.Error(), "nested too deeply") {
		t.Fatalf("error = %v; want a depth error", err)
	}
	if calls > 200 {
		t.Errorf("recursion ran %d levels deep; want it bounded well below that", calls)
	}
}

// TestCaptureOutput pins the capture mode: the nested command's stdout and
// stderr come back in the Result and leave the state's buffers and log
// untouched.
func TestCaptureOutput(t *testing.T) {
	var got testscript.Result
	h := newHarness(t, context.Background(), nil, nil)
	if err := h.engine.Register("capture", testscript.Command(
		testscript.CmdUsage{
			Summary: "invoke echo with output capture",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			got = inv.Invoke(testscript.Call{
				Name:          "echo",
				Args:          []testscript.Arg{testscript.Literal("needle")},
				CaptureOutput: true,
			})
			return nil, got.Err
		}},
	)); err != nil {
		t.Fatal(err)
	}
	h.run(t, "capture\n")

	if want := "needle\n"; got.Stdout != want {
		t.Errorf("captured stdout = %q; want %q", got.Stdout, want)
	}
	if h.state.Stdout() != "" {
		t.Errorf("state stdout buffer = %q; want empty", h.state.Stdout())
	}
}

// TestNestedContextDerivation pins that a supervising command can bound a
// nested invocation with a derived context: parent cancellation and deadlines
// always apply, the nested command observes the derived context, and the
// derived context is canceled when the invocation completes.
func TestNestedContextDerivation(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "timeout", testscript.Command(
		testscript.CmdUsage{
			Summary: "bound a nested invocation by a deadline",
			Args:    "duration command [arg...]",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			d, err := time.ParseDuration(inv.Args[0])
			if err != nil {
				return nil, testscript.Usage(err)
			}
			return nil, inv.Invoke(testscript.Call{
				Name: inv.Args[1],
				Args: inv.Raw[2:],
				Derive: func(parent context.Context) (context.Context, context.CancelFunc) {
					return context.WithTimeout(parent, d)
				},
			}).Err
		}},
	))

	var peeked context.Context
	mustRegister(t, h, "ctxpeek", testscript.Command(
		testscript.CmdUsage{
			Summary: "record the invocation context",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			peeked = inv.Context()
			return nil, nil
		}},
	))

	h.run(t, "timeout 50ms ctxpeek\n")

	// The derived context is canceled when the invocation completes.
	select {
	case <-peeked.Done():
	default:
		t.Error("derived context was not canceled after the invocation completed")
	}

	// The deadline ends the nested command; the state's own context is
	// untouched, so the script keeps running under it.
	if err := h.runErr(
		t,
		"timeout 50ms sleep 30s\n",
	); !strings.Contains(
		err.Error(),
		"sleep 30s: context deadline exceeded",
	) {
		t.Fatalf("error = %v; want the nested sleep deadline", err)
	}
}

// TestCaptureHoldsThroughNestedInvocations pins that a capture opened by a
// supervising command holds for the whole nested execution: output of deeper
// invocations is captured too and does not reach the state's buffers or log.
func TestCaptureHoldsThroughNestedInvocations(t *testing.T) {
	var got testscript.Result
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "fwd", testscript.Command(
		testscript.CmdUsage{
			Summary: "plainly invoke the named command",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Invoke(testscript.Call{Name: inv.Args[0], Args: inv.Raw[1:]}).Err
		}},
	))
	mustRegister(t, h, "capture", testscript.Command(
		testscript.CmdUsage{
			Summary: "invoke echo with output capture",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			got = inv.Invoke(testscript.Call{
				Name:          "fwd",
				Args:          []testscript.Arg{testscript.Literal("echo"), testscript.Literal("deep")},
				CaptureOutput: true,
			})
			return nil, got.Err
		}},
	))
	transcript := h.run(t, "capture\n")

	if want := "deep\n"; got.Stdout != want {
		t.Errorf("captured stdout = %q; want %q", got.Stdout, want)
	}
	if h.state.Stdout() != "" {
		t.Errorf("state stdout buffer = %q; want empty", h.state.Stdout())
	}
	if strings.Contains(transcript, "[stdout]") {
		t.Errorf("captured output leaked into the log: %q", transcript)
	}
}

// TestDeeperCaptureDetaches pins that a nested call opening its own capture
// takes ownership of its subtree's output: the outer capture no longer sees
// it.
func TestDeeperCaptureDetaches(t *testing.T) {
	var results []testscript.Result
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "capture", testscript.Command(
		testscript.CmdUsage{
			Summary: "invoke the named command with output capture",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(testscript.Call{
				Name:          inv.Args[0],
				Args:          inv.Raw[1:],
				CaptureOutput: true,
			})
			results = append(results, res)
			return nil, res.Err
		}},
	))

	h.run(t, "capture capture echo deep\n")

	if len(results) != 2 {
		t.Fatalf("captured %d results; want 2", len(results))
	}
	// The inner capture completes and is recorded first.
	if want := "deep\n"; results[0].Stdout != want {
		t.Errorf("inner capture = %q; want %q", results[0].Stdout, want)
	}
	if results[1].Stdout != "" {
		t.Errorf("outer capture = %q; want empty (the deeper capture detached)", results[1].Stdout)
	}
}

// TestCaptureDoesNotSwallowEngineDiagnostics pins that a command's Logf
// output is engine diagnostics, not command output: capture returns an empty
// Result.Stdout for it while the state log still shows it.
func TestCaptureDoesNotSwallowEngineDiagnostics(t *testing.T) {
	var got testscript.Result
	h := newHarness(t, context.Background(), nil, map[string]string{"data.txt": "needle\n"})
	if err := h.engine.Register("capture", testscript.Command(
		testscript.CmdUsage{
			Summary: "invoke grep with output capture",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			got = inv.Invoke(testscript.Call{
				Name:          "grep",
				Args:          []testscript.Arg{testscript.Literal("needle"), testscript.Literal("data.txt")},
				CaptureOutput: true,
			})
			return nil, got.Err
		}},
	)); err != nil {
		t.Fatal(err)
	}
	transcript := h.run(t, "capture\n")

	if got.Stdout != "" {
		t.Errorf("captured stdout = %q; want empty (diagnostics are not command output)", got.Stdout)
	}
	if want := "matched: needle\n"; !strings.Contains(transcript, want) {
		t.Errorf("engine diagnostics missing from the log: %q", transcript)
	}
}

// TestRawForwardingIsIsolated pins that mutations of a forwarded Raw view
// cannot reach the caller's fragments: the dispatcher clones arguments per
// invocation, so the parsed statement and every caller stay intact.
func TestRawForwardingIsIsolated(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "mangle", testscript.Command(
		testscript.CmdUsage{
			Summary: "mutate the raw arguments in place",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			for _, arg := range inv.Raw {
				for i := range arg {
					arg[i].Text = "mangled"
				}
			}
			return nil, nil
		}},
	))
	mustRegister(t, h, "forward-twice", testscript.Command(
		testscript.CmdUsage{
			Summary: "forward the same fragments to mangle, then to note",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Invoke(testscript.Call{Name: "mangle", Args: inv.Raw}).Err; err != nil {
				return nil, err
			}
			return nil, inv.Invoke(testscript.Call{Name: "note", Args: inv.Raw}).Err
		}},
	))
	h.run(t, "forward-twice original\n")

	want := []string{"original"}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// resourceCmd acquires a named resource, registers its release as a cleanup,
// and runs the remaining arguments inside the scope:
//
//	resource first note hello
type resourceCmd struct {
	h *harness
	// brokenRelease makes every cleanup fail, to exercise cleanup failures.
	brokenRelease bool
	// panicRelease makes every cleanup panic, to exercise panicking cleanups.
	panicRelease bool
}

func (m *resourceCmd) Handlers() testscript.Handlers {
	return testscript.Handlers{Foreground: m.Run}
}

func (m *resourceCmd) Usage() *testscript.CmdUsage {
	return &testscript.CmdUsage{
		Summary: "acquire a resource and run a command in its scope",
		Args:    "<name> <command> [arg...]",
	}
}

func (m *resourceCmd) Run(inv *testscript.Invocation) (testscript.Task, error) {
	if len(inv.Args) < 2 {
		return nil, testscript.ErrUsage
	}
	name := inv.Args[0]
	return nil, inv.InScope(func(s *testscript.Scope) error {
		m.h.log = append(m.h.log, "acquire "+name)
		var cleanupCtx context.Context
		if err := s.OnCleanup(func(ctx context.Context) error {
			cleanupCtx = ctx
			m.h.log = append(m.h.log, "release "+name)
			switch {
			case m.panicRelease:
				panic("release exploded")
			case m.brokenRelease:
				return errors.New("release failed")
			}
			return nil
		}); err != nil {
			return err
		}
		if err := inv.Invoke(testscript.Call{Scope: s, Name: inv.Args[1], Args: inv.Raw[2:]}).Err; err != nil {
			return err
		}
		if cleanupCtx != nil && cleanupCtx.Err() != nil {
			m.h.log = append(m.h.log, "cleanup context was canceled")
		}
		return nil
	})
}

func TestResourceLifecycleIsLIFO(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "resource", &resourceCmd{h: h})

	h.run(t, "resource first resource second note x\n")

	want := []string{"acquire first", "acquire second", "x", "release second", "release first"}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

func TestCleanupRunsOnBodyFailure(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "resource", &resourceCmd{h: h})

	err := h.runErr(t, "resource first boom\n")
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %v; want the primary failure", err)
	}
	if want := []string{"acquire first", "release first"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestCleanupFailuresAreTerminal pins that cleanup failures ride next to the
// primary outcome as engine-classified errors: they surface on success, are
// preserved next to a primary failure, and cannot be absorbed by an
// expectation.
func TestCleanupFailuresAreTerminal(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "brokenresource", &resourceCmd{h: h, brokenRelease: true})

	// A successful body still reports the cleanup failure.
	err := h.runErr(t, "brokenresource first note ok\n")
	if !strings.Contains(err.Error(), "cleanup: release failed") {
		t.Fatalf("error = %v; want the cleanup failure", err)
	}

	// The same holds under a failing body and a negated statement.
	h = newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "brokenresource", &resourceCmd{h: h, brokenRelease: true})
	err = h.runErr(t, "! brokenresource first boom\n")
	if !strings.Contains(err.Error(), "cleanup: release failed") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %v; want primary and cleanup failures preserved", err)
	}
}

// TestPanickingCleanupRunsTheRest pins that a panicking cleanup is converted
// into an engine failure and later cleanups still run.
func TestPanickingCleanupRunsTheRest(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "brokenresource", &resourceCmd{h: h, panicRelease: true})

	err := h.runErr(t, "brokenresource first note ok\n")
	if !strings.Contains(err.Error(), "cleanup panicked") {
		t.Fatalf("error = %v; want the panicking cleanup reported", err)
	}
}

// TestCleanupRunsWhenBodyPanics pins that the panic path disposes the scope
// before the panic surfaces.
func TestCleanupRunsWhenBodyPanics(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "resource", &resourceCmd{h: h})
	mustRegister(t, h, "paniccmd", testscript.Command(
		testscript.CmdUsage{
			Summary: "panic",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			panic("body panic")
		}},
	))

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected the body panic to propagate out of Execute")
		}
		want := []string{"acquire first", "release first"}
		if strings.Join(h.log, "|") != strings.Join(want, "|") {
			t.Errorf("log = %q; want %q", h.log, want)
		}
	}()
	h.run(t, "resource first paniccmd\n")
}

// TestCleanupContextSurvivesCancellation pins that a canceled execution
// context does not cancel disposal: the cleanup observes a live context even
// though the nested command was cut off by the deadline.
func TestCleanupContextSurvivesCancellation(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "timeout", testscript.Command(
		testscript.CmdUsage{
			Summary: "bound a nested invocation by a deadline",
			Args:    "duration command [arg...]",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			d, err := time.ParseDuration(inv.Args[0])
			if err != nil {
				return nil, testscript.Usage(err)
			}
			return nil, inv.Invoke(testscript.Call{
				Name: inv.Args[1],
				Args: inv.Raw[2:],
				Derive: func(parent context.Context) (context.Context, context.CancelFunc) {
					return context.WithTimeout(parent, d)
				},
			}).Err
		}},
	))
	mustRegister(t, h, "resource", &resourceCmd{h: h})

	err := h.runErr(t, "timeout 50ms resource first sleep 30s\n")
	if !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("error = %v; want the nested deadline", err)
	}
	if want := []string{"acquire first", "release first"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestContextFlowsThroughScopes pins that a scope inherits the invocation
// context it was opened in, so a context derived outside a scope governs
// nested execution inside it.
func TestContextFlowsThroughScopes(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "timeout", testscript.Command(
		testscript.CmdUsage{
			Summary: "bound a nested invocation by a deadline",
			Args:    "duration command [arg...]",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			d, err := time.ParseDuration(inv.Args[0])
			if err != nil {
				return nil, testscript.Usage(err)
			}
			return nil, inv.Invoke(testscript.Call{
				Name: inv.Args[1],
				Args: inv.Raw[2:],
				Derive: func(parent context.Context) (context.Context, context.CancelFunc) {
					return context.WithTimeout(parent, d)
				},
			}).Err
		}},
	))
	sleep, ok := h.engine.Lookup("sleep")
	if !ok {
		t.Fatal("sleep is not registered")
	}
	mustRegister(t, h, "scoped", &scopedCmd{h: h, inner: sleep})

	err := h.runErr(t, "timeout 50ms scoped sleep sleep 30s\n")
	if !strings.Contains(err.Error(), "sleep 30s: context deadline exceeded") {
		t.Fatalf("error = %v; want the nested sleep deadline", err)
	}
}

// TestBackgroundSurvivesScopeDisposal pins the boundary to the legacy
// background model: a scope's disposal does not touch background commands,
// which are owned by the state, run under the state's base context, and are
// reaped by wait or CloseAndWait.
func TestBackgroundSurvivesScopeDisposal(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "resource", &resourceCmd{h: h})

	h.run(t, "resource first note in-scope\nsleep 60s &\n")

	closeErr := h.state.CloseAndWait(io.Discard)
	if closeErr == nil || !strings.Contains(closeErr.Error(), "sleep 60s: context canceled") {
		t.Fatalf("close = %v; want the pending background command reaped", closeErr)
	}
}

// TestPlainInvokeContinuesTheScopeChain pins that a plain Invoke from a
// command dispatched inside a scope resolves through the same scope chain:
// the scope does not stop at the first nested invocation.
func TestPlainInvokeContinuesTheScopeChain(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "provide", testscript.Command(
		testscript.CmdUsage{
			Summary: "store a value in the scope, then run the named command",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				if err := s.SetValue("handle", "thing"); err != nil {
					return err
				}
				return inv.Invoke(testscript.Call{Scope: s, Name: inv.Args[0], Args: inv.Raw[1:]}).Err
			})
		}},
	))
	mustRegister(t, h, "forward", testscript.Command(
		testscript.CmdUsage{
			Summary: "plainly invoke the named command",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Invoke(testscript.Call{Name: inv.Args[0], Args: inv.Raw[1:]}).Err
		}},
	))
	mustRegister(t, h, "use", testscript.Command(
		testscript.CmdUsage{
			Summary: "report the scope value",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			v, ok := inv.Value("handle")
			h.log = append(h.log, fmt.Sprintf("%v %v", v, ok))
			return nil, nil
		}},
	))

	h.run(t, "provide forward use\n")

	want := []string{"thing true"}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestNestedScopes pins stepwise shadowing across nested scopes: the
// innermost binding wins, and both unwind after the scopes close.
func TestNestedScopes(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	rec := func(label string) testscript.Cmd {
		return testscript.Command(
			testscript.CmdUsage{
				Summary: label,
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				h.log = append(h.log, label)
				return nil, nil
			}},
		)
	}
	mustRegister(t, h, "describe", rec("base"))
	mustRegister(t, h, "outer-binding", rec("outer-binding"))
	mustRegister(t, h, "middle", testscript.Command(
		testscript.CmdUsage{
			Summary: "open a second nested scope",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s2 *testscript.Scope) error {
				if err := s2.Bind("describe", rec("inner-binding")); err != nil {
					return err
				}
				return inv.Invoke(testscript.Call{Scope: s2, Name: "describe"}).Err
			})
		}},
	))
	mustRegister(t, h, "nest2", testscript.Command(
		testscript.CmdUsage{
			Summary: "open a nested scope, bind describe, run middle",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s1 *testscript.Scope) error {
				if err := s1.Bind("describe", rec("outer-binding")); err != nil {
					return err
				}
				return inv.Invoke(testscript.Call{Scope: s1, Name: "middle"}).Err
			})
		}},
	))

	h.run(t, "describe\nnest2\ndescribe\n")

	want := []string{"base", "inner-binding", "base"}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestTopLevelHelpListsCommands pins that bare help lists the engine-level
// commands even when no scope is active.
func TestTopLevelHelpListsCommands(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	transcript := h.run(t, "help\n")
	if !strings.Contains(transcript, "commands:\n\n") {
		t.Errorf("transcript:\n%s\nwant the command listing", transcript)
	}
	if !strings.Contains(transcript, "grep [-count=N] [-q] 'pattern'") {
		t.Errorf("transcript:\n%s\nwant the engine commands listed", transcript)
	}
}

// TestStopNextToCleanupFailureFailsTheScript pins that a stop next to a
// cleanup failure is not a pure control outcome: the script fails with both
// outcomes preserved instead of stopping cleanly.
func TestStopNextToCleanupFailureFailsTheScript(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "brokenresource", &resourceCmd{h: h, brokenRelease: true})

	err := h.runErr(t, "brokenresource first stop\n")
	if !strings.Contains(err.Error(), "stop") || !strings.Contains(err.Error(), "cleanup: release failed") {
		t.Fatalf("error = %v; want the stop and the cleanup failure preserved", err)
	}
}

// TestNativeCommandsStillWork guards that the refactored default commands
// keep behaving when driven programmatically alongside synthetic ones.
func TestNativeCommandsAlongsideSynthetic(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	h := newHarness(t, context.Background(), nil, map[string]string{"data.txt": "payload\n"})
	h.run(t, `modifier x exec sh -c 'cat > out.txt < data.txt'
exists out.txt
modifier x grep payload out.txt
`)
}
