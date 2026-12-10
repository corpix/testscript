// Operation lifecycle validation: native background operations, background
// intent forwarded through modifiers, named waiting and cancellation,
// scope-owned operations, teardown ordering, and retryable teardown, driven
// through the public surface.

package script_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"git.tatikoma.dev/corpix/testscript"
)

// workerCmd starts a background worker that terminates by observing its
// context: it is canceled by a cancel request, by its deadline, or by its
// owner scope's disposal, and reports the cause through its recorded log.
type workerCmd struct {
	h *harness
}

func (m *workerCmd) Usage() *script.CmdUsage {
	return &script.CmdUsage{Summary: "start a background worker", Async: true}
}

func (m *workerCmd) Run(inv *script.Invocation) (script.Task, error) {
	ctx := inv.Context()
	m.h.log = append(m.h.log, "start "+inv.OperationName)
	return func(context.Context) (string, string, error) {
		<-ctx.Done()
		if cause := context.Cause(ctx); cause != nil && cause != context.Canceled {
			m.h.log = append(m.h.log, "cause "+cause.Error())
		}
		return "", "", ctx.Err()
	}, nil
}

// probe reports the state of the named operation: canceled-by-request,
// still running, or unknown.
type probeCmd struct {
	h *harness
}

func (m *probeCmd) Usage() *script.CmdUsage {
	return &script.CmdUsage{Summary: "report an operation's state", Args: "name"}
}

func (m *probeCmd) Run(inv *script.Invocation) (script.Task, error) {
	op, ok := inv.Operation(inv.Args[0])
	if !ok {
		m.h.log = append(m.h.log, "unknown "+inv.Args[0])
		return nil, nil
	}
	select {
	case <-op.Done():
		if op.Canceled() {
			m.h.log = append(m.h.log, "done-canceled "+op.Name())
		} else {
			m.h.log = append(m.h.log, "done "+op.Name())
		}
	default:
		m.h.log = append(m.h.log, "running "+op.Name())
	}
	return nil, nil
}

func newOperationHarness(t *testing.T) *harness {
	h := newHarness(t, context.Background(), nil, nil)
	for name, cmd := range map[string]script.Cmd{
		"worker": &workerCmd{h: h},
		"probe":  &probeCmd{h: h},
	} {
		if err := h.engine.Register(name, cmd); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func TestNamedOperationsWaitAndCancel(t *testing.T) {
	h := newOperationHarness(t)
	h.run(t, "worker &first\ncancel first\nwait first\nprobe first\n")

	// The wait collected the operation and released its name: the probe
	// afterwards reports it as unknown.
	want := []string{"start first", "cause canceled by request", "unknown first"}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

func TestOperationNameCollision(t *testing.T) {
	h := newOperationHarness(t)
	var log bytes.Buffer
	err := h.engine.Execute(h.state, "script.txt", bufio.NewReader(strings.NewReader("worker &first\nworker &first\n")), &log)
	if err == nil || !strings.Contains(err.Error(), "already used by an unfinished operation") {
		t.Fatalf("execute error = %v; want a name collision", err)
	}
	// The first worker is still pending: CloseAndWait reaps it and reports
	// the disposal cancellation.
	cerr := h.state.CloseAndWait(&log)
	if cerr == nil || !strings.Contains(cerr.Error(), "scope is closing") {
		t.Fatalf("close = %v; want the pending worker reaped and reported", cerr)
	}
}

func TestOperationNameReleasedByCollect(t *testing.T) {
	h := newOperationHarness(t)
	// The first wait collects (and releases) the name; the second worker
	// reuses it; the second wait observes the fresh worker still running.
	h.run(t, "worker &first\ncancel first\nwait first\nworker &first\nprobe first\n")

	want := []string{"start first", "cause canceled by request", "start first", "running first"}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

func TestWaitUnknownOperation(t *testing.T) {
	h := newOperationHarness(t)
	err := h.runErr(t, "wait no-such\n")
	if !strings.Contains(err.Error(), `unknown operation "no-such"`) {
		t.Fatalf("error = %v; want an unknown-operation error", err)
	}
}

func TestOperationOutputCollectedByWait(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "emitter", script.Command(
		script.CmdUsage{Summary: "emit output in the background", Async: true},
		func(inv *script.Invocation) (script.Task, error) {
			return func(context.Context) (string, string, error) {
				return "emitted\n", "", nil
			}, nil
		}))
	h.run(t, "emitter &first\nwait first\n")

	if want := "emitted\n"; h.state.Stdout() != want {
		t.Errorf("stdout buffer = %q; want %q", h.state.Stdout(), want)
	}
}

func TestModifierComposesWithBackground(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "modifier", script.Command(
		script.CmdUsage{Summary: "invoke the named command", Args: "<ignored> <command> [arg...]"},
		func(inv *script.Invocation) (script.Task, error) {
			if len(inv.Args) < 2 {
				return nil, script.ErrUsage
			}
			return nil, inv.Invoke(script.Call{
				Name:          inv.Args[1],
				Args:          inv.Raw[2:],
				Background:    inv.Background,
				OperationName: inv.OperationName,
			}).Err
		}))

	h.run(t, "modifier x worker &first\ncancel first\nwait first\nprobe first\n")

	want := []string{"start first", "cause canceled by request", "unknown first"}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want exactly one worker behind the modifier", h.log)
	}
}

// TestOperationSurvivesInitiatingInvocation pins that a background operation
// outlives the command that started it: the starting command returns before
// the operation terminates, and the state teardown joins it.
func TestOperationSurvivesInitiatingInvocation(t *testing.T) {
	h := newOperationHarness(t)
	release := make(chan struct{})
	mustRegister(t, h, "held", script.Command(
		script.CmdUsage{Summary: "hold until released", Async: true},
		func(inv *script.Invocation) (script.Task, error) {
			return func(context.Context) (string, string, error) {
				<-release
				return "", "", nil
			}, nil
		}))

	h.run(t, "held &first\nprobe first\n")
	if want := []string{"running first"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}

	close(release)
	if err := h.state.CloseAndWait(io.Discard); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestScopeOwnedOperation pins that an operation started inside a scope is
// owned by it: leaving the scope without collecting the operation cancels it
// and fails the script with the disposal reported.
func TestScopeOwnedOperation(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "scopedworker", script.Command(
		script.CmdUsage{Summary: "start a worker owned by the scope"},
		func(inv *script.Invocation) (script.Task, error) {
			return nil, inv.InScope(func(s *script.Scope) error {
				return s.Invoke(script.Call{Name: "worker", Background: true, OperationName: "w"}).Err
			})
		}))

	err := h.runErr(t, "scopedworker\n")
	if !strings.Contains(err.Error(), `"w"`) || !strings.Contains(err.Error(), "scope is closing") {
		t.Fatalf("error = %v; want the disposal-canceled worker reported", err)
	}
}

// TestBackgroundDelegationThroughScopeIsTransient pins that a background
// operation dispatched through a handler-internal scope is owned by that
// scope: leaving the scope cancels it and fails the script, instead of
// silently keeping an operation whose scope is gone. A wrapper that wants
// the operation to outlive its statement dispatches it through the
// enclosing scope (see TestModifierComposesWithBackground).
func TestBackgroundDelegationThroughScopeIsTransient(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wrapS", script.Command(
		script.CmdUsage{Summary: "dispatch a background worker through an internal scope"},
		func(inv *script.Invocation) (script.Task, error) {
			return nil, inv.InScope(func(s *script.Scope) error {
				return s.Invoke(script.Call{Name: "worker", Background: true, OperationName: "w"}).Err
			})
		}))

	err := h.runErr(t, "wrapS &w\n")
	if !strings.Contains(err.Error(), `"w"`) || !strings.Contains(err.Error(), "scope is closing") {
		t.Fatalf("error = %v; want the scope-transient operation reported", err)
	}
}

// TestDelegationAccounting pins the exactly-one-operation accounting for
// delegating commands: a nested call that registered the operation satisfies
// the statement's intent; a nested call that failed must not let the command
// silently drop the intent; a fallback task after a failed delegation
// produces exactly one operation; and a second forwarded intent is an engine
// error.
func TestDelegationAccounting(t *testing.T) {
	h := newOperationHarness(t)

	mustRegister(t, h, "fallback", script.Command(
		script.CmdUsage{Summary: "delegate, then fall back to its own worker"},
		func(inv *script.Invocation) (script.Task, error) {
			if err := inv.Invoke(script.Call{Name: "nosuch", Background: true}).Err; err == nil {
				return nil, errors.New("want the nested call to fail")
			}
			return func(context.Context) (string, string, error) {
				h.log = append(h.log, "fallback ran")
				return "", "", nil
			}, nil
		}))
	mustRegister(t, h, "swallow", script.Command(
		script.CmdUsage{Summary: "delegate and hide the nested failure"},
		func(inv *script.Invocation) (script.Task, error) {
			_ = inv.Invoke(script.Call{Name: "nosuch", Background: true}).Err
			return nil, nil
		}))
	mustRegister(t, h, "twice", script.Command(
		script.CmdUsage{Summary: "forward the background intent twice"},
		func(inv *script.Invocation) (script.Task, error) {
			if err := inv.Invoke(script.Call{Name: "worker", Background: true}).Err; err != nil {
				return nil, err
			}
			return nil, inv.Invoke(script.Call{Name: "worker", Background: true}).Err
		}))

	h.run(t, "fallback &fb\nwait fb\n")
	if want := "fallback ran"; strings.Join(h.log, "|") != want {
		t.Errorf("log = %q; want %q", h.log, want)
	}

	var log bytes.Buffer
	err := h.engine.Execute(h.state, "script.txt", bufio.NewReader(strings.NewReader("swallow &s\n")), &log)
	if err == nil || !strings.Contains(err.Error(), "discarded a failed nested call") {
		t.Fatalf("execute error = %v; want the hidden failure rejected", err)
	}

	err = h.engine.Execute(h.state, "script.txt", bufio.NewReader(strings.NewReader("twice &d\n")), &log)
	if err == nil || !strings.Contains(err.Error(), "forwarded the background intent more than once") {
		t.Fatalf("execute error = %v; want the second forward rejected", err)
	}
	// The first forward registered a live worker: disposal cancels and
	// reports it; a further CloseAndWait is clean.
	if err := h.state.CloseAndWait(&log); err == nil {
		t.Error("close = nil; want the pending worker reported")
	}
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

// TestBackgroundDelegationThroughScopeCollectsInside pins that a wrapper may
// delegate the statement's background intent through a handler-opened scope
// and collect the operation inside it: collection before disposal leaves
// nothing transient, and the statement succeeds with exactly one operation.
func TestBackgroundDelegationThroughScopeCollectsInside(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wrapcollect", script.Command(
		script.CmdUsage{Summary: "delegate through an internal scope and collect"},
		func(inv *script.Invocation) (script.Task, error) {
			return nil, inv.InScope(func(s *script.Scope) error {
				if err := s.Invoke(script.Call{Name: "worker", Background: true, OperationName: "w"}).Err; err != nil {
					return err
				}
				op, ok := s.Operation("w")
				if !ok {
					return errors.New("operation w missing")
				}
				// The operation lives only within the scope: stop it and
				// collect it before the disposal.
				op.Cancel()
				op.Collect()
				return nil
			})
		}))

	h.run(t, "wrapcollect &w\n")
	if want := "start w|cause canceled by request"; strings.Join(h.log, "|") != want {
		t.Errorf("log = %q; want %q", h.log, want)
	}
	// The collected operation is canceled at disposal without being
	// reported: its outcome was already consumed.
	var log bytes.Buffer
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("close = %v; want a clean disposal", err)
	}
}

// TestTeardownOrdering pins the lifecycle contract: owned operations are
// canceled, they terminate, and only then do the scope's cleanups run.
func TestTeardownOrdering(t *testing.T) {
	h := newOperationHarness(t)
	var order []string
	mustRegister(t, h, "resource", script.Command(
		script.CmdUsage{Summary: "open a resource, start an operation using it, close after"},
		func(inv *script.Invocation) (script.Task, error) {
			return nil, inv.InScope(func(s *script.Scope) error {
				if err := s.OnCleanup(func(context.Context) error {
					order = append(order, "close")
					return nil
				}); err != nil {
					return err
				}
				return s.Invoke(script.Call{Name: "user", Background: true}).Err
			})
		}))
	mustRegister(t, h, "user", script.Command(
		script.CmdUsage{Summary: "use the resource until canceled", Async: true},
		func(inv *script.Invocation) (script.Task, error) {
			ctx := inv.Context()
			return func(context.Context) (string, string, error) {
				<-ctx.Done()
				order = append(order, "user done")
				return "", "", ctx.Err()
			}, nil
		}))

	// The scope disposal cancels the operation; the cleanup runs only after
	// the operation has terminated. The uncollected disposal cancellation
	// fails the script.
	err := h.runErr(t, "resource\n")
	if !strings.Contains(err.Error(), "user: context canceled") {
		t.Fatalf("error = %v; want the disposal cancellation reported", err)
	}
	if got := strings.Join(order, "|"); got != "user done|close" {
		t.Errorf("order = %q; want the operation terminating before the cleanup", got)
	}
}

// TestStuckOperationFailClosedAndRetry pins the safe failure policy: an
// operation that ignores its cancellation blocks the scope's disposal — the
// cleanups are not run, the failure is terminal and retryable — and once the
// operation terminates, a retry completes the teardown.
func TestStuckOperationFailClosedAndRetry(t *testing.T) {
	h := newOperationHarness(t)
	h.state.ShutdownTimeout = 100 * time.Millisecond

	release := make(chan struct{})
	var mu sync.Mutex
	var order []string
	record := func(step string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, step)
	}
	snapshot := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), order...)
	}
	mustRegister(t, h, "stuck", script.Command(
		script.CmdUsage{Summary: "ignore cancellation until released", Async: true},
		func(inv *script.Invocation) (script.Task, error) {
			return func(context.Context) (string, string, error) {
				<-release
				record("terminated")
				return "", "", nil
			}, nil
		}))
	mustRegister(t, h, "scopedstuck", script.Command(
		script.CmdUsage{Summary: "scope with the stuck operation and a cleanup"},
		func(inv *script.Invocation) (script.Task, error) {
			return nil, inv.InScope(func(s *script.Scope) error {
				if err := s.OnCleanup(func(context.Context) error {
					record("cleanup")
					return nil
				}); err != nil {
					return err
				}
				return s.Invoke(script.Call{Name: "stuck", Background: true}).Err
			})
		}))

	var log bytes.Buffer
	err := h.engine.Execute(h.state, "script.txt", bufio.NewReader(strings.NewReader("scopedstuck\n")), &log)
	if err == nil || !strings.Contains(err.Error(), "did not stop") {
		t.Fatalf("execute = %v; want the stuck operation reported", err)
	}
	for _, want := range []string{
		`"<anonymous>"`, // anonymous operations are named in diagnostics
		"exceeded by",   // the overrun is reported as a positive duration
		"1 cleanup(s) were not run",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v; want it to mention %s", err, want)
		}
	}
	if strings.Contains(log.String(), "cleanup") {
		t.Errorf("the cleanups ran while the operation was still stuck: %s", log.String())
	}

	// The operation terminates; the retry completes the teardown, running
	// the cleanup after the operation is gone.
	close(release)
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := strings.Join(snapshot(), "|"); got != "terminated|cleanup" {
		t.Errorf("order = %q; want the operation terminating before the cleanup", got)
	}
}

// TestTeardownDrainCancelsOwnedOperations pins that a stuck child scope does
// not stop the parent's drain: the parent's own operations are still asked
// to stop and their outcomes join the failure, and a retry after the child
// terminates completes the teardown.
func TestTeardownDrainCancelsOwnedOperations(t *testing.T) {
	h := newOperationHarness(t)
	h.state.ShutdownTimeout = 100 * time.Millisecond

	release := make(chan struct{})
	mustRegister(t, h, "stuck", script.Command(
		script.CmdUsage{Summary: "ignore cancellation until released", Async: true},
		func(inv *script.Invocation) (script.Task, error) {
			return func(context.Context) (string, string, error) {
				<-release
				return "", "", nil
			}, nil
		}))
	mustRegister(t, h, "scopedstuck", script.Command(
		script.CmdUsage{Summary: "scope with the stuck operation"},
		func(inv *script.Invocation) (script.Task, error) {
			return nil, inv.InScope(func(s *script.Scope) error {
				return s.Invoke(script.Call{Name: "stuck", Background: true}).Err
			})
		}))
	stopped := make(chan struct{})
	mustRegister(t, h, "stops", script.Command(
		script.CmdUsage{Summary: "stop when canceled", Async: true},
		func(inv *script.Invocation) (script.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				close(stopped)
				return "", "", ctx.Err()
			}, nil
		}))

	var log bytes.Buffer
	err := h.engine.Execute(h.state, "script.txt", bufio.NewReader(strings.NewReader("stops &top\nscopedstuck\n")), &log)
	if err == nil || !strings.Contains(err.Error(), "did not stop") {
		t.Fatalf("execute error = %v; want the stuck operation reported", err)
	}
	// The stuck child must not stop the drain: the root scope's own
	// operation is asked to stop first, joined under the full bound, and
	// both failures are reported together.
	if err := h.state.CloseAndWait(&log); err == nil ||
		!strings.Contains(err.Error(), "did not stop") || !strings.Contains(err.Error(), `"top"`) {
		t.Fatalf("close = %v; want the stuck child and the canceled top-level operation", err)
	}
	// The join waited for the operation: its task observed the cancellation.
	<-stopped
	// The stuck child stays registered for the retry until it terminates.
	if err := h.state.CloseAndWait(&log); err == nil {
		t.Error("retry before termination = nil; want the stuck child reported again")
	}
	close(release)
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("retry after termination: %v", err)
	}
}

// TestOperationInheritsInvocationDeadline pins that a background operation
// carries the initiating invocation's effective deadline: it is canceled by
// the deadline, and the deadline is visible before that.
func TestOperationInheritsInvocationDeadline(t *testing.T) {
	var sawDeadline bool
	h := newOperationHarness(t)
	mustRegister(t, h, "bounded", script.Command(
		script.CmdUsage{Summary: "derive a deadline for a background worker and join it"},
		func(inv *script.Invocation) (script.Task, error) {
			if err := inv.Invoke(script.Call{
				Name: inv.Args[0],
				Derive: func(p context.Context) (context.Context, context.CancelFunc) {
					return context.WithTimeout(p, 50*time.Millisecond)
				},
				Background:    true,
				OperationName: "dl",
			}).Err; err != nil {
				return nil, err
			}
			// join the operation and collect it: the deadline error surfaces
			// here and the name is released
			op, ok := inv.Operation("dl")
			if !ok {
				return nil, errors.New("operation dl missing")
			}
			res := op.Collect()
			return nil, res.Err
		}))
	mustRegister(t, h, "deadlinecheck", script.Command(
		script.CmdUsage{Summary: "record the invocation deadline", Async: true},
		func(inv *script.Invocation) (script.Task, error) {
			d, ok := inv.Context().Deadline()
			sawDeadline = ok && !d.IsZero()
			ctx := inv.Context()
			return func(context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}))

	if err := h.runErr(t, "bounded deadlinecheck\n"); !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("error = %v; want the operation deadline", err)
	}
	if !sawDeadline {
		t.Error("the operation context did not expose the inherited deadline")
	}
}

// TestScopeTeardownSurvivesCleanupPanic pins that a panicking cleanup is
// reported and later cleanups still run, on the operation-driven path.
func TestScopeTeardownSurvivesCleanupPanic(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "panicky", script.Command(
		script.CmdUsage{Summary: "scope with a panicking cleanup and a later one"},
		func(inv *script.Invocation) (script.Task, error) {
			return nil, inv.InScope(func(s *script.Scope) error {
				if err := s.OnCleanup(func(context.Context) error {
					panic("cleanup exploded")
				}); err != nil {
					return err
				}
				if err := s.OnCleanup(func(context.Context) error {
					h.log = append(h.log, "later cleanup ran")
					return nil
				}); err != nil {
					return err
				}
				return nil
			})
		}))

	err := h.runErr(t, "panicky\n")
	if !strings.Contains(err.Error(), "cleanup panicked") {
		t.Fatalf("error = %v; want the panicking cleanup reported", err)
	}
	if want := []string{"later cleanup ran"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestConcurrentEnginesWithOperations pins that independent scripts sharing
// one engine, each with their own operations, do not interfere.
func TestConcurrentEnginesWithOperations(t *testing.T) {
	engine := newOperationEngine(t)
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
			text := "worker &w\ncancel w\nwait w\n"
			if err := engine.Execute(s, "script.txt", bufio.NewReader(strings.NewReader(text)), io.Discard); err != nil {
				t.Errorf("execute: %v", err)
			}
		}()
	}
	wg.Wait()
}

// newOperationEngine returns an engine shared by concurrent scripts, with
// the worker command registered once before any execution.
func newOperationEngine(t *testing.T) *script.Engine {
	engine := script.NewEngine()
	if err := engine.Register("worker", script.Command(
		script.CmdUsage{Summary: "worker", Async: true},
		func(inv *script.Invocation) (script.Task, error) {
			ctx := inv.Context()
			return func(context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		})); err != nil {
		t.Fatal(err)
	}
	return engine
}

// TestIndependentCancellationIsNotConcealed pins that an operation which
// fails with a self-inflicted context.Canceled keeps that failure: no
// cancellation is ever requested for it, so nothing reclassifies the
// outcome as a benign requested cancellation.
func TestIndependentCancellationIsNotConcealed(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "selfcancel", script.Command(
		script.CmdUsage{Summary: "fail with context.Canceled independently", Async: true},
		func(inv *script.Invocation) (script.Task, error) {
			// fails on its own after a short delay: no cancellation is ever
			// requested for this operation
			return func(context.Context) (string, string, error) {
				<-time.After(50 * time.Millisecond)
				return "", "", fmt.Errorf("inner: %w", context.Canceled)
			}, nil
		}))

	err := h.runErr(t, "selfcancel &x\nwait x\n")
	if !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("error = %v; want the independent failure preserved", err)
	}
}

// TestPanickingBackgroundTaskIsReported pins that a panicking task becomes
// an engine-classified failure: the operation completes, wait reports it,
// and the process survives.
func TestPanickingBackgroundTaskIsReported(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "panictask", script.Command(
		script.CmdUsage{Summary: "panic in the background", Async: true},
		func(inv *script.Invocation) (script.Task, error) {
			return func(context.Context) (string, string, error) {
				panic("background explosion")
			}, nil
		}))

	err := h.runErr(t, "panictask &p\nwait p\n")
	if !strings.Contains(err.Error(), "operation panicked") || !strings.Contains(err.Error(), "background explosion") {
		t.Fatalf("error = %v; want the panicking task reported", err)
	}
}
