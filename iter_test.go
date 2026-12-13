// Composition tests for the built-in iter command: iteration sources,
// the temporary variable binding and its restoration, nesting, scope and
// output semantics, and the usage contract — all through the public surface.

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
	"time"

	"git.tatikoma.dev/corpix/testscript"
)

// argRecorder records each invocation's arguments verbatim, so a spurious
// split, join, or transformation of an iteration value cannot hide behind
// a join of the outputs.
type argRecorder struct {
	h *harness
}

func (r *argRecorder) Handlers() testscript.Handlers {
	return testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
		// The %q rendering pins both the argument count and the exact
		// bytes: a spurious split cannot hide behind a join.
		r.h.appendLog(fmt.Sprintf("%q", inv.Args))
		return nil, nil
	}}
}

func (r *argRecorder) Usage() *testscript.CmdUsage {
	return &testscript.CmdUsage{Summary: "record its arguments", Args: "arg..."}
}

// argWant renders the recorded log entries for one onearg call per
// iteration value.
func argWant(values ...string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = fmt.Sprintf("%q", []string{v})
	}
	return out
}

// newIterHarness wires the harness with the argument recorder the iter
// tests share; the built-in commands, including iter, come from the default
// engine the harness already configures.
func newIterHarness(t *testing.T, ctx context.Context) *harness {
	t.Helper()
	h := newHarness(t, ctx, nil, nil)
	mustRegister(t, h, "onearg", &argRecorder{h: h})
	return h
}

func TestIterValuesInOrder(t *testing.T) {
	h := newIterHarness(t, context.Background())
	out := h.run(t, "iter values HOST router1 router2 router3 do\n    echo $HOST\nend\nstdout '^router3$'\n")
	if n := strings.Count(out, "> echo $HOST"); n != 3 {
		t.Errorf("transcript shows %d block executions; want 3:\n%s", n, out)
	}
}

// TestIterValuesOneArgumentPerValue pins that each argument is exactly one
// iteration value: quoting preserves spaces, an empty argument is one empty
// value, and no value is word-split, re-expanded, or reinterpreted.
func TestIterValuesOneArgumentPerValue(t *testing.T) {
	h := newIterHarness(t, context.Background())
	h.run(t, `env D=RECURSED
iter values VALUE 'hello world' '' $D '$D' do
    onearg $VALUE
end
`)
	want := argWant("hello world", "", "RECURSED", "$D")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

func TestIterValuesEmptySequence(t *testing.T) {
	h := newIterHarness(t, context.Background())
	out := h.run(t, "iter values ITEM do\n    echo unreachable\nend\necho after\n")
	if strings.Contains(out, "unreachable") {
		t.Errorf("transcript = %q; want the block never to execute", out)
	}
	if _, ok := h.state.LookupEnv("ITEM"); ok {
		t.Error("ITEM is set; want an empty sequence to bind nothing")
	}
}

// TestIterValuesExpandOnce pins that the values are expanded once, before
// the iteration begins: changes made during the iteration do not reach the
// remaining values.
func TestIterValuesExpandOnce(t *testing.T) {
	h := newIterHarness(t, context.Background())
	h.run(t, `env VALUE=initial
iter values ITEM $VALUE second third do
    env VALUE=changed
    echo $ITEM
end
stdout '^third$'
`)
	if v, _ := h.state.LookupEnv("VALUE"); v != "changed" {
		t.Errorf("VALUE = %q; want the block's mutation to persist", v)
	}
}

// TestIterLinesTable pins the exact line semantics for the documented cases
// and the no-trailing-delimiter shapes: LF delimits, a trailing delimiter
// adds no final empty value, and every other byte is preserved.
func TestIterLinesTable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  []string
	}{
		{"empty", "", nil},
		{"bare text", "a", []string{"a"}},
		{"trailing LF", "a\n", []string{"a"}},
		{"two lines", "a\nb\n", []string{"a", "b"}},
		{"empty line between", "a\n\nb\n", []string{"a", "", "b"}},
		{"single LF", "\n", []string{""}},
		{"two LFs", "\n\n", []string{"", ""}},
		{"padded", " a \n", []string{" a "}},
		{"CR is not normalized", "a\r\n", []string{"a\r"}},
		{"last line without LF", "a\nb", []string{"a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newIterHarness(t, context.Background())
			mustRegister(t, h, "emit", emitter(tc.input, ""))
			h.run(t, "emit\niter lines VALUE do\n    onearg $VALUE\nend\n")
			want := argWant(tc.want...)
			if !slices.Equal(h.log, want) {
				t.Errorf("log = %q; want %q", h.log, want)
			}
		})
	}
}

func TestIterLinesLongLine(t *testing.T) {
	h := newIterHarness(t, context.Background())
	long := strings.Repeat("x", 256*1024)
	mustRegister(t, h, "emit", emitter(long+"\nshort\n", ""))
	h.run(t, "emit\niter lines L do\n    onearg $L\nend\n")
	want := argWant(long, "short")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q of length %d; want the long line and the short one", h.log, len(want))
	}
}

// TestIterLinesSnapshot pins that the complete input is read once, before
// the first iteration: output the block produces does not change what the
// iterator visits.
func TestIterLinesSnapshot(t *testing.T) {
	h := newIterHarness(t, context.Background())
	mustRegister(t, h, "emit", emitter("first\nsecond\n", ""))
	mustRegister(t, h, "loud", emitter("noise\n", ""))
	h.run(t, `emit
iter lines VALUE do
    onearg $VALUE
    loud
end
`)
	want := argWant("first", "second")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
	if got, want := h.state.Stdout(), "noise\n"; got != want {
		t.Errorf("stdout buffer = %q; want the last block's output %q", got, want)
	}
}

// TestIterNULRejected pins that a value containing a NUL byte is an
// operation failure before any iteration runs: no block executes, the
// variable is never bound, and the classification is absorbable by an
// expectation like any operation failure.
func TestIterNULRejected(t *testing.T) {
	h := newIterHarness(t, context.Background())
	mustRegister(t, h, "emit", emitter("bad\x00value\n", ""))
	err := h.runErr(t, "env KEEP=before\nemit\niter lines KEEP do\n    onearg unreachable\nend\n")
	if !errors.Is(err, testscript.ErrOperation) || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("error = %v; want a classified operation failure naming the NUL byte", err)
	}
	if len(h.log) != 0 {
		t.Errorf("log = %q; want no block execution", h.log)
	}
	if v, ok := h.state.LookupEnv("KEEP"); !ok || v != "before" {
		t.Errorf("KEEP = %q, %v; want the destination unchanged", v, ok)
	}

	// The `?` prefix tolerates it, and the script continues.
	h2 := newIterHarness(t, context.Background())
	mustRegister(t, h2, "emit", emitter("bad\x00value\n", ""))
	h2.run(t, "emit\n? iter lines ITEM do\n    onearg unreachable\nend\necho after\n")

	// The values source rejects a NUL value the same way. A parsed script
	// cannot carry a NUL argument, so the invocation is programmatic.
	h3 := newIterHarness(t, context.Background())
	mustRegister(t, h3, "nulvalues", testscript.Command(
		testscript.CmdUsage{Summary: "iterate over a value with a NUL byte", Block: "<action...>"},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Invoke(testscript.Call{
				Name: "iter",
				Args: []testscript.Arg{
					testscript.Literal("values"),
					testscript.Literal("ITEM"),
					testscript.Literal("bad\x00"),
				},
				Block: inv.Block(),
			}).Err
		}},
	))
	err = h3.runErr(t, "nulvalues do\n    onearg unreachable\nend\n")
	if !errors.Is(err, testscript.ErrOperation) || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("error = %v; want the values source to reject the NUL byte", err)
	}
	if len(h3.log) != 0 {
		t.Errorf("log = %q; want no block execution", h3.log)
	}
}

// TestIterRestoresPriorValue pins the restoration of the three prior states:
// an absent variable becomes absent again, an empty value stays an assigned
// empty value, and a nonempty value comes back exactly.
func TestIterRestoresPriorValue(t *testing.T) {
	h := newIterHarness(t, context.Background())

	h.run(t, "iter values A one do\n    onearg $A\nend\n")
	if _, ok := h.state.LookupEnv("A"); ok {
		t.Error("A is set after the iteration; want it absent again")
	}

	h.run(t, "env B=\niter values B two do\n    onearg $B\nend\n")
	if v, ok := h.state.LookupEnv("B"); !ok || v != "" {
		t.Errorf("B = %q, %v; want the assigned empty value restored", v, ok)
	}
	if !slices.Contains(h.state.Environ(), "B=") {
		t.Errorf("Environ = %q; want B set to the empty value, not unset", h.state.Environ())
	}

	h.run(t, "env C=original\niter values C three do\n    onearg $C\nend\n")
	if v, ok := h.state.LookupEnv("C"); !ok || v != "original" {
		t.Errorf("C = %q, %v; want the original value restored", v, ok)
	}

	// An empty sequence never binds, so a prior value survives untouched.
	h.run(t, "env D=original\niter values D do\n    echo unreachable\nend\n")
	if v, ok := h.state.LookupEnv("D"); !ok || v != "original" {
		t.Errorf("D = %q, %v; want it untouched by the empty sequence", v, ok)
	}
}

func TestIterSubprocessInheritance(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	h := newIterHarness(t, context.Background())
	h.run(t, `iter values V alice bob do
    exec sh -c 'printf "%s\n" "$V"'
end
stdout '^bob$'
exec sh -c 'printf "%s\n" "${V:-unset}"'
stdout '^unset$'
`)
}

// TestIterAssignmentsInsideBlock pins that the block may modify the
// iteration variable for the remainder of the current iteration, that the
// next iteration assigns its own value, and that the original value is
// restored regardless — while unrelated assignments persist.
func TestIterAssignmentsInsideBlock(t *testing.T) {
	h := newIterHarness(t, context.Background())
	h.run(t, `env ITEM=original
iter values ITEM first second do
    echo $ITEM
    env ITEM=modified
    echo $ITEM
    onearg end-of-$ITEM
    env OTHER=persisted
end
env ITEM OTHER
stdout '^ITEM=original$'
stdout '^OTHER=persisted$'
`)
	if want := argWant("end-of-modified", "end-of-modified"); !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestIterNestedSameName pins that the inner iterator restores the outer
// iterator's current value when it exits.
func TestIterNestedSameName(t *testing.T) {
	h := newIterHarness(t, context.Background())
	h.run(t, `env ITEM=original
iter values ITEM outer1 outer2 do
    onearg $ITEM
    iter values ITEM inner1 inner2 do
        onearg $ITEM
    end
    onearg $ITEM
end
env ITEM
stdout '^ITEM=original$'
`)
	want := argWant(
		"outer1", "inner1", "inner2", "outer1",
		"outer2", "inner1", "inner2", "outer2",
	)
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

func TestIterNestedDistinctNames(t *testing.T) {
	h := newIterHarness(t, context.Background())
	h.run(t, `iter values HOST r1 r2 do
    iter values IFACE eth0 eth1 do
        onearg $HOST-$IFACE
    end
end
`)
	want := argWant("r1-eth0", "r1-eth1", "r2-eth0", "r2-eth1")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestIterNestedLines iterates nested iterators over independently captured
// inputs: the inner source reads the stdout the outer block last produced.
func TestIterNestedLines(t *testing.T) {
	h := newIterHarness(t, context.Background())
	mustRegister(t, h, "emitouter", emitter("x\ny\n", ""))
	mustRegister(t, h, "emitinner", emitter("i\n", ""))
	h.run(t, `emitouter
iter lines O do
    onearg outer=$O
    emitinner
    iter lines I do
        onearg inner=$I
    end
end
`)
	want := argWant("outer=x", "inner=i", "outer=y", "inner=i")
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

func TestIterStateIsolation(t *testing.T) {
	h1 := newIterHarness(t, context.Background())
	h2 := newIterHarness(t, context.Background())
	h1.run(t, "iter values V x do\n    onearg $V\nend\n")
	if _, ok := h2.state.LookupEnv("V"); ok {
		t.Error("V is set in the second state; want the script states isolated")
	}
	if _, ok := h1.state.LookupEnv("V"); ok {
		t.Error("V is set in the first state; want it restored after the iteration")
	}
}

// TestIterRestoresAfterFailures pins that the previous state is restored
// when the block fails, whatever the classification, and that the original
// outcome reaches the script.
func TestIterRestoresAfterFailures(t *testing.T) {
	for _, tc := range []struct {
		name, setup, cmd string
		wantSet          bool
		want             string
	}{
		{"operation failure", "env ITEM=original\n", "opfail", true, "original"},
		{"assertion failure", "env ITEM=original\n", "assertfail", true, "original"},
		{"usage failure", "env ITEM=original\n", "usage", true, "original"},
		{"unclassified failure", "env ITEM=original\n", "boom", true, "original"},
		{"restores empty", "env ITEM=\n", "opfail", true, ""},
		{"removes absent", "", "opfail", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newIterHarness(t, context.Background())
			script := tc.setup + "iter values ITEM first second do\n    " + tc.cmd + "\nend\necho unreachable\n"
			if err := h.runErr(t, script); err == nil {
				t.Fatal("the failing block did not fail the script")
			}
			v, ok := h.state.LookupEnv("ITEM")
			if ok != tc.wantSet || ok && v != tc.want {
				t.Errorf("ITEM = %q, %v; want set=%v value=%q", v, ok, tc.wantSet, tc.want)
			}
		})
	}
}

// TestIterRestoresAfterStop pins that a stop inside the block ends the
// script cleanly — the control outcome propagates untouched — and that the
// variable is restored on the way out.
func TestIterRestoresAfterStop(t *testing.T) {
	h := newIterHarness(t, context.Background())
	out := h.run(t, "env ITEM=original\niter values ITEM first do\nstop\nend\necho unreachable\n")
	if strings.Contains(out, "unreachable") {
		t.Errorf("transcript = %q; want the stop to end the script", out)
	}
	if v, ok := h.state.LookupEnv("ITEM"); !ok || v != "original" {
		t.Errorf("ITEM = %q, %v; want the original value restored", v, ok)
	}
}

// TestIterRestoresAfterCancellation pins that cancellation spent inside the
// block fails the iteration with the context outcome, and that restoration
// does not depend on the execution context remaining active. The state's
// context is canceled from the test goroutine once the block's task has
// started, so the outcome does not depend on any timer.
func TestIterRestoresAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newIterHarness(t, ctx)
	started := make(chan struct{})
	mustRegister(t, h, "hang", testscript.Command(
		testscript.CmdUsage{Summary: "block until the context is done"},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			taskCtx := inv.Context()
			return func(context.Context) (string, string, error) {
				close(started)
				<-taskCtx.Done()
				return "", "", taskCtx.Err()
			}, nil
		}},
	))

	done := make(chan error, 1)
	go func() {
		var log bytes.Buffer
		done <- h.engine.Execute(
			h.state,
			"testscript.txt",
			bufio.NewReader(strings.NewReader("iter values ITEM first second do\nhang\nend\necho unreachable\n")),
			&log,
		)
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v; want the context outcome propagated", err)
	}
	if _, ok := h.state.LookupEnv("ITEM"); ok {
		t.Error("ITEM is set; want the bound variable unbound after the cancellation")
	}
}

// TestIterCancellationBetweenIterations pins the per-value cancellation
// check: the context is spent after a successful block execution, so the
// next value is not visited, the context outcome propagates, and the bound
// variable is restored.
func TestIterCancellationBetweenIterations(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newIterHarness(t, ctx)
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
		}},
	))

	done := make(chan error, 1)
	go func() {
		var log bytes.Buffer
		done <- h.engine.Execute(
			h.state,
			"testscript.txt",
			bufio.NewReader(strings.NewReader("iter values ITEM first second do\nonearg $ITEM\nhold\nend\n")),
			&log,
		)
	}()
	<-started
	// The cancellation lands while the first block's task is still running;
	// the block itself succeeds once released.
	cancel()
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v; want the context outcome propagated", err)
	}
	if want := argWant("first"); !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want exactly one block execution", h.log)
	}
	if _, ok := h.state.LookupEnv("ITEM"); ok {
		t.Error("ITEM is set; want the bound variable unbound after the cancellation")
	}
}

// TestIterCanceledBeforeBegin pins the cancellation check before the first
// iteration: nothing is bound and no block executes.
func TestIterCanceledBeforeBegin(t *testing.T) {
	h := newIterHarness(t, context.Background())
	mustRegister(t, h, "spentiter", testscript.Command(
		testscript.CmdUsage{Summary: "iterate under an already-expired context", Block: "<action...>"},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Invoke(testscript.Call{
				Name: "iter",
				Args: []testscript.Arg{
					testscript.Literal("values"),
					testscript.Literal("ITEM"),
					testscript.Literal("first"),
				},
				Block: inv.Block(),
				Derive: func(p context.Context) (context.Context, context.CancelFunc) {
					return context.WithDeadline(p, time.Now().Add(-time.Second))
				},
			}).Err
		}},
	))
	err := h.runErr(t, "spentiter do\n    onearg unreachable\nend\n")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v; want the context outcome propagated", err)
	}
	if len(h.log) != 0 {
		t.Errorf("log = %q; want no block execution", h.log)
	}
	if _, ok := h.state.LookupEnv("ITEM"); ok {
		t.Error("ITEM is set; want nothing bound before the first iteration")
	}
}

// TestIterPanicRestoresVariable pins that restoration runs during panic
// unwinding, and that the panic itself is not swallowed.
func TestIterPanicRestoresVariable(t *testing.T) {
	h := newIterHarness(t, context.Background())
	mustRegister(t, h, "panicnow", testscript.Command(
		testscript.CmdUsage{Summary: "panic"},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			panic("boom")
		}},
	))
	defer func() {
		r := recover()
		if r != "boom" {
			t.Fatalf("recover = %v; want the original panic value", r)
		}
		if v, ok := h.state.LookupEnv("ITEM"); !ok || v != "original" {
			t.Errorf("ITEM = %q, %v; want the original value restored during unwinding", v, ok)
		}
	}()
	var log bytes.Buffer
	_ = h.engine.Execute(
		h.state,
		"testscript.txt",
		bufio.NewReader(strings.NewReader("env ITEM=original\niter values ITEM first do\npanicnow\nend\n")),
		&log,
	)
	t.Fatal("the panic did not unwind")
}

// TestIterBackgroundOperationsKeepOwners pins that the iterator creates no
// scope of its own: operations started inside the block are owned where a
// plain statement would own them, and an enclosing scope's disposal still
// cancels them.
func TestIterBackgroundOperationsKeepOwners(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "iter", testscript.Iter())
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "cancel", testscript.Cancel())
	mustRegister(t, h, "open", testscript.Command(
		testscript.CmdUsage{Summary: "register a cleanup"},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Scope().OnCleanup(func(context.Context) error { return nil })
		}},
	))
	h.run(t, "iter values I first do\n    worker &w\nend\ncancel *w\nwait *w\n")
	if !slices.Contains(h.log, "start w") {
		t.Errorf("log = %q; want the worker started inside the block", h.log)
	}

	err := h.runErr(t, "with open db do\niter values I first do\nworker &w\nend\nend\n")
	if !strings.Contains(err.Error(), `"w"`) || !strings.Contains(err.Error(), "scope is closing") {
		t.Fatalf("error = %v; want the disposal-canceled worker reported", err)
	}
}

// TestIterExpectedFailureContinues pins that an expected failure handled
// inside the block does not terminate the iteration.
func TestIterExpectedFailureContinues(t *testing.T) {
	h := newIterHarness(t, context.Background())
	h.run(t, `iter values ITEM first second do
    ? exists missing.txt
    echo $ITEM
end
stdout '^second$'
`)
	if got, want := h.state.Stdout(), "second\n"; got != want {
		t.Errorf("stdout buffer = %q; want both iterations to have run", got)
	}
}

// TestIterStopsAfterUnhandledFailure pins that the first unhandled block
// failure stops the iteration: later values are not visited, and the
// original classified outcome reaches the statement.
func TestIterStopsAfterUnhandledFailure(t *testing.T) {
	h := newIterHarness(t, context.Background())
	err := h.runErr(t, `iter values ITEM one two three do
    echo $ITEM
    exists missing.txt
end
`)
	if !errors.Is(err, testscript.ErrAssertion) {
		t.Errorf("error = %v; want the block's assertion failure preserved", err)
	}
	if got, want := h.state.Stdout(), "one\n"; got != want {
		t.Errorf("stdout buffer = %q; want only the first iteration's output", got)
	}
}

// TestIterOutputSemantics pins that the iterator emits nothing of its own:
// the buffers hold the last block execution's output, and an empty sequence
// preserves both streams.
func TestIterOutputSemantics(t *testing.T) {
	h := newIterHarness(t, context.Background())
	mustRegister(t, h, "emit", emitter("kept\n", "diag\n"))
	h.run(t, "iter values I first second third do\n    echo $I\nend\nstdout '^third$'\n")

	h.run(t, "emit\niter values I do\n    onearg unreachable\nend\n")
	if got, want := h.state.Stdout(), "kept\n"; got != want {
		t.Errorf("stdout buffer = %q; want %q preserved by the empty sequence", got, want)
	}
	if got, want := h.state.Stderr(), "diag\n"; got != want {
		t.Errorf("stderr buffer = %q; want %q preserved by the empty sequence", got, want)
	}
}

// TestIterUnderCaptureOutput pins the engine integration: an iteration
// executed through a capture-carrying invocation reports the whole subtree's
// output in the result, keeps it out of the state's buffers, and restores
// the variable before the nested invocation returns.
func TestIterUnderCaptureOutput(t *testing.T) {
	h := newIterHarness(t, context.Background())
	var res testscript.Result
	mustRegister(t, h, "itercap", testscript.Command(
		testscript.CmdUsage{Summary: "iterate under a capture", Block: "<action...>"},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res = inv.Invoke(testscript.Call{
				Name: "iter",
				Args: []testscript.Arg{
					testscript.Literal("values"),
					testscript.Literal("ITEM"),
					testscript.Literal("first"),
					testscript.Literal("second"),
				},
				Block:         inv.Block(),
				CaptureOutput: true,
			})
			return nil, res.Err
		}},
	))
	mustRegister(t, h, "emit", emitter("outer\n", ""))
	h.run(t, "emit\nitercap do\n    echo $ITEM\nend\n")
	if res.Err != nil {
		t.Fatalf("iteration error: %v", res.Err)
	}
	if want := "first\nsecond\n"; res.Stdout != want {
		t.Errorf("captured stdout = %q; want %q", res.Stdout, want)
	}
	if res.Stderr != "" {
		t.Errorf("captured stderr = %q; want it empty", res.Stderr)
	}
	if got, want := h.state.Stdout(), "outer\n"; got != want {
		t.Errorf("stdout buffer = %q; want the enclosing output preserved", got)
	}
	if _, ok := h.state.LookupEnv("ITEM"); ok {
		t.Error("ITEM is set; want the variable restored before the invocation returned")
	}
}

// TestIterScopeSemantics pins that the block executes in the existing scope:
// commands bound by an enclosing with stay available inside the iteration,
// and a with inside the block opens a fresh resource per iteration. The
// scoped resource commands come from the with tests' harness.
func TestIterScopeSemantics(t *testing.T) {
	h := withResourceHarness(t)
	h.run(t, `with open db do
    iter values I one two do
        use
    end
end
`)
	h.run(t, `iter values NAME a b do
    with open $NAME do
        use
    end
end
`)
	want := []string{"use db", "use db", "close db", "use a", "close a", "use b", "close b"}
	if !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestIterControlOutcomeThroughWith pins that a stop inside the block
// propagates as a control outcome — not collapsed into a failure — and the
// enclosing scope still disposes.
func TestIterControlOutcomeThroughWith(t *testing.T) {
	h := withResourceHarness(t)
	out := h.run(t, "with open db do\niter values I one do\nstop\nend\nend\necho unreachable\n")
	if strings.Contains(out, "unreachable") {
		t.Errorf("transcript = %q; want the stop to end the script", out)
	}
	if want := []string{"close db"}; !slices.Equal(h.log, want) {
		t.Errorf("log = %q; want the disposal's cleanup", h.log)
	}
}

// TestIterUsage pins the usage contract: every malformed invocation is a
// terminal usage failure, and the background form is rejected before any
// side effect.
func TestIterUsage(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"no arguments", "iter\n"},
		{"selector only", "iter values do\nend\n"},
		{"unknown source", "iter unknown ITEM do\n    onearg $ITEM\nend\n"},
		{"lines surplus argument", "iter lines ITEM extra do\n    onearg $ITEM\nend\n"},
		{"values missing block", "iter values ITEM first\n"},
		{"lines missing block", "iter lines ITEM\n"},
		{"digit-leading name", "iter values 1BAD one do\nend\n"},
		{"hyphenated name", "iter values BAD-NAME one do\nend\n"},
		{"slash name", "iter values / one do\nend\n"},
		{"colon name", "iter values : one do\nend\n"},
		{"empty name", "iter values '' one do\nend\n"},
		{"background anonymous", "iter values ITEM one & do\n    onearg $ITEM\nend\n"},
		{"background named", "iter values ITEM one &job do\n    onearg $ITEM\nend\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newIterHarness(t, context.Background())
			err := h.runErr(t, tc.script)
			if !errors.Is(err, testscript.ErrUsage) {
				t.Fatalf("error = %v; want a terminal usage failure", err)
			}
			if strings.Contains(tc.name, "background") {
				if _, ok := h.state.LookupEnv("ITEM"); ok {
					t.Error("ITEM is set; want the background rejection before any side effect")
				}
			}
		})
	}

	// Usage errors are terminal: negation and tolerance do not absorb them.
	for _, script := range []string{
		"! iter unknown X do\nend\n",
		"? iter lines X extra do\nend\n",
		"! iter values ITEM one & do\nend\n",
	} {
		h := newIterHarness(t, context.Background())
		err := h.runErr(t, script)
		if !errors.Is(err, testscript.ErrUsage) {
			t.Errorf("%q: error = %v; want the usage failure reported under the expectation", script, err)
		}
	}
}

func TestIterHelp(t *testing.T) {
	h := newIterHarness(t, context.Background())
	mustRegister(t, h, "help", testscript.Help())
	out := h.run(t, "help iter\n")
	if !strings.Contains(out, "iter values NAME [VALUE...] | lines NAME") {
		t.Errorf("transcript:\n%s\nwant the iter usage", out)
	}
	if !strings.Contains(out, "run a block once per iteration value") {
		t.Errorf("transcript:\n%s\nwant the iter summary", out)
	}
}
