// Composition tests driven from outside the engine package: synthetic
// commands that exercise only the public extension surface, most notably a
// modifier that invokes other registered commands without knowing their
// implementation.

package script_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"git.tatikoma.dev/corpix/testscript"
)

var errBoom = errors.New("boom")

// harness wires an engine, a fresh state, and synthetic commands, and runs
// scripts against them.
type harness struct {
	engine *script.Engine
	state  *script.State
	dir    string
	log    []string
}

func newHarness(t *testing.T, ctx context.Context, env []string, files map[string]string) *harness {
	t.Helper()
	if env == nil {
		env = []string{"PATH=" + os.Getenv("PATH")}
	}
	h := &harness{engine: &script.Engine{Cmds: script.DefaultCmds(), Conds: script.DefaultConds()}}
	for name, impl := range map[string]script.Cmd{
		"note":       h.noteCmd(),
		"boom":       failCmd(errBoom),
		"opfail":     failCmd(script.Operation(errBoom)),
		"assertfail": failCmd(script.Assertion(errBoom)),
		"usage":      failCmd(script.ErrUsage),
		"recurse":    recurseCmd(),
	} {
		h.engine.Cmds[name] = impl
	}
	h.engine.Cmds["modifier"] = &modifierCmd{h: h}

	dir := t.TempDir()
	for name, data := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0666); err != nil {
			t.Fatal(err)
		}
	}
	h.dir = dir

	s, err := script.NewState(ctx, dir, env)
	if err != nil {
		t.Fatal(err)
	}
	h.state = s
	return h
}

// run executes a script and returns the transcript with the work directory
// collapsed to "$WORK".
func (h *harness) run(t *testing.T, script string) string {
	t.Helper()
	var log bytes.Buffer
	err := h.engine.Execute(h.state, "script.txt", bufio.NewReader(strings.NewReader(script)), &log)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	return strings.ReplaceAll(log.String(), h.dir, "$WORK")
}

// runErr executes a script that must fail and returns Execute's error.
func (h *harness) runErr(t *testing.T, script string) error {
	t.Helper()
	var log bytes.Buffer
	err := h.engine.Execute(h.state, "script.txt", bufio.NewReader(strings.NewReader(script)), &log)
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
func (h *harness) noteCmd() script.Cmd {
	return script.Command(
		script.CmdUsage{Summary: "record the arguments", Args: "what..."},
		func(inv *script.Invocation) (script.WaitFunc, error) {
			h.log = append(h.log, strings.Join(inv.Args, " "))
			return nil, nil
		})
}

// failCmd always fails with the given error.
func failCmd(err error) script.Cmd {
	return script.Command(
		script.CmdUsage{Summary: "fail"},
		func(inv *script.Invocation) (script.WaitFunc, error) {
			return nil, err
		})
}

// recurseCmd invokes itself count-1 times through the public invocation
// mechanism.
func recurseCmd() script.Cmd {
	return script.Command(
		script.CmdUsage{Summary: "recurse", Args: "count"},
		func(inv *script.Invocation) (script.WaitFunc, error) {
			n, err := strconv.Atoi(inv.Args[0])
			if err != nil {
				return nil, script.Usage(err)
			}
			if n <= 1 {
				return nil, nil
			}
			return nil, inv.Invoke("recurse", script.Literal(strconv.Itoa(n-1)))
		})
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

func (m *modifierCmd) Usage() *script.CmdUsage {
	return &script.CmdUsage{Summary: "invoke another command", Args: "<ignored> <name> [arg...]"}
}

func (m *modifierCmd) Run(inv *script.Invocation) (script.WaitFunc, error) {
	if len(inv.Args) < 2 {
		return nil, script.ErrUsage
	}
	m.h.log = append(m.h.log, "modifier "+strings.Join(inv.Args, " "))
	return nil, inv.Invoke(inv.Args[1], inv.Raw[2:]...)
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
		{name: "unknown command under negation fails", line: "! modifier x no-such-command", wantErr: "unknown command"},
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
	want := "script.txt:1: modifier x boom: script.txt:1: boom: boom"
	if err.Error() != want {
		t.Fatalf("error = %v; want %q", err, want)
	}

	// A classified failure forwarded through the modifier keeps its
	// classification.
	h = newHarness(t, context.Background(), nil, nil)
	err = h.runErr(t, "modifier x opfail\n")
	if !errors.Is(err, script.ErrOperation) || !errors.Is(err, errBoom) {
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
	h.engine.Cmds["leaf"] = script.Command(
		script.CmdUsage{Summary: "record the goroutine"},
		func(inv *script.Invocation) (script.WaitFunc, error) {
			leafGID = goroutineID()
			return nil, nil
		})
	h.engine.Cmds["gidmod"] = script.Command(
		script.CmdUsage{Summary: "invoke leaf"},
		func(inv *script.Invocation) (script.WaitFunc, error) {
			modifierGID = goroutineID()
			return nil, inv.Invoke("leaf")
		})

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
	engine := &script.Engine{Cmds: script.DefaultCmds(), Conds: script.DefaultConds()}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := script.NewState(context.Background(), t.TempDir(), nil)
			if err != nil {
				t.Error(err)
				return
			}
			scriptText := "echo hi\nstdout 'hi'\n"
			if err := engine.Execute(s, "script.txt", bufio.NewReader(strings.NewReader(scriptText)), io.Discard); err != nil {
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

	var frame *script.Invocation
	h.engine.Cmds["capture"] = script.Command(
		script.CmdUsage{Summary: "retain the invocation"},
		func(inv *script.Invocation) (script.WaitFunc, error) {
			frame = inv
			return nil, nil
		})
	h.run(t, "capture\n")

	var calls int
	h.engine.Cmds["self"] = script.Command(
		script.CmdUsage{Summary: "invoke self through the retained frame"},
		func(inv *script.Invocation) (script.WaitFunc, error) {
			calls++
			return nil, frame.Invoke("self")
		})

	err := frame.Invoke("self")
	if err == nil || !strings.Contains(err.Error(), "nested too deeply") {
		t.Fatalf("error = %v; want a depth error", err)
	}
	if calls > 200 {
		t.Errorf("recursion ran %d levels deep; want it bounded well below that", calls)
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
