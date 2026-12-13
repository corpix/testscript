// Operation lifecycle validation: native background operations, background
// intent forwarded through modifiers, named waiting and cancellation,
// scope-owned operations, teardown ordering, and retryable teardown, driven
// through the public surface.

package testscript_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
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

// refinedKey marks a forward's derivation, so a fallback task can prove it
// does not run under the failed attempt's context.
type refinedKey struct{}

func (m *workerCmd) Handlers() testscript.Handlers {
	return testscript.Handlers{Foreground: m.Run, Background: m.Run}
}

func (m *workerCmd) Usage() *testscript.CmdUsage {
	return &testscript.CmdUsage{Summary: "start a background worker"}
}

func (m *workerCmd) Run(inv *testscript.Invocation) (testscript.Task, error) {
	ctx := inv.Context()
	m.h.appendLog("start " + inv.OperationName)
	return func(context.Context) (string, string, error) {
		<-ctx.Done()
		if cause := context.Cause(ctx); cause != nil && cause != context.Canceled {
			m.h.appendLog("cause " + cause.Error())
		}
		return "", "", ctx.Err()
	}, nil
}

// probe reports the state of the named operation: canceled-by-request,
// still running, or unknown.
type probeCmd struct {
	h *harness
}

func (m *probeCmd) Handlers() testscript.Handlers {
	return testscript.Handlers{Foreground: m.Run}
}

func (m *probeCmd) Usage() *testscript.CmdUsage {
	return &testscript.CmdUsage{Summary: "report an operation's state", Args: "name"}
}

func (m *probeCmd) Run(inv *testscript.Invocation) (testscript.Task, error) {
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
	return newOperationHarnessContext(t, context.Background())
}

func newOperationHarnessContext(t *testing.T, ctx context.Context) *harness {
	h := newHarness(t, ctx, nil, nil)
	for name, cmd := range map[string]testscript.Cmd{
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
	h.run(t, "worker &first\ncancel *first\nwait *first\nprobe first\n")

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
	err := h.engine.Execute(
		h.state,
		"testscript.txt",
		bufio.NewReader(strings.NewReader("worker &first\nworker &first\n")),
		&log,
	)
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
	h.run(t, "worker &first\ncancel *first\nwait *first\nworker &first\nprobe first\n")

	want := []string{"start first", "cause canceled by request", "start first", "running first"}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

func TestWaitUnknownOperation(t *testing.T) {
	h := newOperationHarness(t)
	err := h.runErr(t, "wait *no-such\n")
	if !strings.Contains(err.Error(), `unknown operation "no-such"`) {
		t.Fatalf("error = %v; want an unknown-operation error", err)
	}
}

func TestOperationOutputCollectedByWait(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "emitter", testscript.Command(
		testscript.CmdUsage{
			Summary: "emit output in the background",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				return "emitted\n", "", nil
			}, nil
		}),
	))
	h.run(t, "emitter &first\nwait *first\n")

	if want := "emitted\n"; h.state.Stdout() != want {
		t.Errorf("stdout buffer = %q; want %q", h.state.Stdout(), want)
	}
}

func TestModifierComposesWithBackground(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "modifier", testscript.Command(
		testscript.CmdUsage{
			Summary: "invoke the named command",
			Args:    "<ignored> <command> [arg...]",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if len(inv.Args) < 2 {
				return nil, testscript.ErrUsage
			}
			return nil, inv.Forward(testscript.Call{
				Name: inv.Args[1],
				Args: inv.Raw[2:],
			}).Err
		}),
	))

	h.run(t, "modifier x worker &first\ncancel *first\nwait *first\nprobe first\n")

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
	mustRegister(t, h, "held", testscript.Command(
		testscript.CmdUsage{
			Summary: "hold until released",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				<-release
				return "", "", nil
			}, nil
		}),
	))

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
	mustRegister(t, h, "scopedworker", testscript.Command(
		testscript.CmdUsage{
			Summary: "start a worker owned by the scope",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				return inv.Start(testscript.Call{Scope: s, Name: "worker"}, "w").Err
			})
		}},
	))

	err := h.runErr(t, "scopedworker\n")
	if !strings.Contains(err.Error(), `"w"`) || !strings.Contains(err.Error(), "scope is closing") {
		t.Fatalf("error = %v; want the disposal-canceled worker reported", err)
	}
}

// TestBackgroundDelegationThroughScopeContinues pins that a background
// header delegating through a handler-opened scope continues its reserved
// operation: the operation is owned by the scope that reserved it (the
// header's), survives the statement, and is reported at the teardown.
func TestBackgroundDelegationThroughScopeContinues(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wrapS", testscript.Command(
		testscript.CmdUsage{
			Summary: "dispatch a background worker through an internal scope",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				return inv.Forward(testscript.Call{Scope: s, Name: "worker"}).Err
			})
		}),
	))

	h.run(t, "wrapS &w\nprobe w\n")
	if want := []string{"start w", "running w"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want the operation started and running", h.log)
	}
	// The teardown joins the operation and reports it.
	var log bytes.Buffer
	err := h.state.CloseAndWait(&log)
	if err == nil || !strings.Contains(err.Error(), `"w"`) {
		t.Fatalf("close = %v; want the operation reported", err)
	}
}

func TestDelegationAccounting(t *testing.T) {
	h := newOperationHarness(t)

	mustRegister(t, h, "fallback", testscript.Command(
		testscript.CmdUsage{
			Summary: "delegate, then fall back to its own worker",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Forward(testscript.Call{Name: "nosuch"}).Err; err == nil {
				return nil, errors.New("want the nested call to fail")
			}
			return func(context.Context) (string, string, error) {
				h.appendLog("fallback ran")
				return "", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "swallow", testscript.Command(
		testscript.CmdUsage{
			Summary: "delegate and hide the nested failure",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			_ = inv.Forward(testscript.Call{Name: "nosuch"}).Err
			return nil, nil
		}),
	))
	mustRegister(t, h, "twice", testscript.Command(
		testscript.CmdUsage{
			Summary: "forward the background intent twice",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Forward(testscript.Call{Name: "worker"}).Err; err != nil {
				return nil, err
			}
			return nil, inv.Forward(testscript.Call{Name: "worker"}).Err
		}),
	))

	h.run(t, "fallback &fb\nwait *fb\n")
	if want := "fallback ran"; strings.Join(h.log, "|") != want {
		t.Errorf("log = %q; want %q", h.log, want)
	}

	var log bytes.Buffer
	err := h.engine.Execute(h.state, "testscript.txt", bufio.NewReader(strings.NewReader("swallow &s\n")), &log)
	if err == nil || !strings.Contains(err.Error(), "discarded the background intent") {
		t.Fatalf("execute error = %v; want the hidden failure rejected", err)
	}

	err = h.engine.Execute(h.state, "testscript.txt", bufio.NewReader(strings.NewReader("twice &d\n")), &log)
	if err == nil || !strings.Contains(err.Error(), "the background intent has already been satisfied") {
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
	mustRegister(t, h, "wrapcollect", testscript.Command(
		testscript.CmdUsage{
			Summary: "delegate through an internal scope and collect",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				if err := inv.Forward(testscript.Call{Scope: s, Name: "worker"}).Err; err != nil {
					return err
				}
				op, ok := s.Operation("w")
				if !ok {
					return errors.New("operation w missing")
				}
				// The operation lives only within the scope: stop it and
				// collect it before the disposal.
				op.Cancel()
				op.Collect(context.Background())
				return nil
			})
		}),
	))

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

// TestTeardownStuckChildDefersParentDisposal pins that a scope whose child
// is still stuck stays closing: its cleanups are not run — the child's
// operation may still be using the resources they would release — the stuck
// descendant stays registered for the retry, and once it terminates the
// disposal completes innermost-first.
func TestTeardownStuckChildDefersParentDisposal(t *testing.T) {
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
	mustRegister(t, h, "stuck", testscript.Command(
		testscript.CmdUsage{
			Summary: "ignore cancellation until released",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				<-release
				record("terminated")
				return "", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "inner", testscript.Command(
		testscript.CmdUsage{
			Summary: "open a scope holding the stuck operation",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(g *testscript.Scope) error {
				if err := g.OnCleanup(func(context.Context) error { record("cleanup G"); return nil }); err != nil {
					return err
				}
				return inv.Start(testscript.Call{Scope: g, Name: "stuck"}, "").Err
			})
		}},
	))
	mustRegister(t, h, "outer", testscript.Command(
		testscript.CmdUsage{
			Summary: "open a scope around the inner one",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				if err := s.OnCleanup(func(context.Context) error { record("cleanup C"); return nil }); err != nil {
					return err
				}
				return inv.Invoke(testscript.Call{Scope: s, Name: "inner"}).Err
			})
		}},
	))

	var log bytes.Buffer
	err := h.engine.Execute(h.state, "testscript.txt", bufio.NewReader(strings.NewReader("outer\n")), &log)
	if err == nil || !strings.Contains(err.Error(), "did not stop") {
		t.Fatalf("execute error = %v; want the stuck operation reported", err)
	}
	// No cleanup runs while the grandchild is stuck, at any scope level.
	if err := h.state.CloseAndWait(&log); err == nil || !strings.Contains(err.Error(), "did not stop") {
		t.Fatalf("close = %v; want the stuck grandchild reported", err)
	}
	if got := strings.Join(snapshot(), "|"); got != "" {
		t.Errorf("order = %q; want no cleanups while the grandchild is stuck", got)
	}
	close(release)
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := strings.Join(snapshot(), "|"); got != "terminated|cleanup G|cleanup C" {
		t.Errorf("order = %q; want the disposal completing innermost-first", got)
	}
}

// TestStuckJoinKeepsSiblingsAndOutcomes pins the join under one shared
// bound: a stuck operation does not consume the budget of its cooperative
// siblings — the sibling is joined and its outcome reported, not marked
// stuck — and outcomes already collected before the bound expired are
// reported alongside the stuck operations.
func TestStuckJoinKeepsSiblingsAndOutcomes(t *testing.T) {
	h := newOperationHarness(t)
	h.state.ShutdownTimeout = 100 * time.Millisecond

	release := make(chan struct{})
	stopped := make(chan struct{})
	mustRegister(t, h, "stuck", testscript.Command(
		testscript.CmdUsage{
			Summary: "ignore cancellation until released",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				<-release
				return "", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "quitter", testscript.Command(
		testscript.CmdUsage{
			Summary: "stop when canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				close(stopped)
				return "", "", ctx.Err()
			}, nil
		}),
	))
	mustRegister(t, h, "failer", testscript.Command(
		testscript.CmdUsage{
			Summary: "fail immediately",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				return "", "", errors.New("boom")
			}, nil
		}),
	))
	mustRegister(t, h, "trio", testscript.Command(
		testscript.CmdUsage{
			Summary: "start a stuck, a cooperative, and a failing operation",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				for _, c := range []struct{ cmd, op string }{
					{"stuck", "a"},
					{"quitter", "b"},
					{"failer", "f"},
				} {
					if err := inv.Start(testscript.Call{Scope: s, Name: c.cmd}, c.op).Err; err != nil {
						return err
					}
				}
				return nil
			})
		}},
	))

	var log bytes.Buffer
	err := h.engine.Execute(h.state, "testscript.txt", bufio.NewReader(strings.NewReader("trio\n")), &log)
	if err == nil {
		t.Fatal("execute = nil; want the stuck operation reported")
	}
	// The stuck list names only the stuck operation; the cooperative
	// sibling is joined and reported by cause, and so is the failure.
	for _, want := range []string{
		`"a" did not stop`,
		`"b" was canceled by scope is closing`,
		"boom",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v; want it to mention %s", err, want)
		}
	}
	if strings.Contains(err.Error(), `"a", "b"`) {
		t.Errorf("error = %v; want the cooperative sibling outside the stuck list", err)
	}
	// The cooperative sibling was joined: its task observed the cancel.
	<-stopped
}

// TestForegroundLaunchesMultipleBackgroundOperations pins that the
// exactly-one-operation rule bounds a background statement's intent: a
// foreground command may start several background operations — directly and
// through handler-opened scopes — and a background delegating command may
// re-forward after a failed attempt, until one forward registers.
func TestForegroundLaunchesMultipleBackgroundOperations(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "pair", testscript.Command(
		testscript.CmdUsage{
			Summary: "start two workers directly",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Start(testscript.Call{Name: "worker"}, "first").Err; err != nil {
				return nil, err
			}
			return nil, inv.Start(testscript.Call{Name: "worker"}, "second").Err
		}},
	))
	mustRegister(t, h, "scopedpair", testscript.Command(
		testscript.CmdUsage{
			Summary: "start two workers through one handler-opened scope",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				for _, name := range []string{"s1", "s2"} {
					if err := inv.Start(testscript.Call{Scope: s, Name: "worker"}, name).Err; err != nil {
						return err
					}
				}
				return nil
			})
		}},
	))
	mustRegister(t, h, "retryforwards", testscript.Command(
		testscript.CmdUsage{
			Summary: "forward until a nested call registers",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Forward(testscript.Call{Name: "nosuch"}).Err; err == nil {
				return nil, errors.New("want the first forward to fail")
			}
			// The retry keeps the statement's operation name: the forward
			// continues the reservation.
			return nil, inv.Forward(testscript.Call{Name: "worker"}).Err
		}),
	))

	h.run(t, "pair\ncancel *first\nwait *first\ncancel *second\nwait *second\n"+
		"retryforwards &retry\ncancel *retry\nwait *retry\n")
	// The cause is logged by the worker goroutine, so the entries arrive
	// unordered: compare as sets.
	want := []string{
		"start first", "start second", "start retry",
		"cause canceled by request", "cause canceled by request", "cause canceled by request",
	}
	got := append([]string(nil), h.log...)
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}

	// Through a handler-opened scope the operations are scope-owned: the
	// disposal cancels both and the statement fails transiently — not with
	// a double-forward engine error.
	var log bytes.Buffer
	err := h.engine.Execute(h.state, "testscript.txt", bufio.NewReader(strings.NewReader("scopedpair\n")), &log)
	if err == nil || !strings.Contains(err.Error(), "scope is closing") ||
		strings.Contains(err.Error(), "more than once") {
		t.Fatalf("execute error = %v; want the scope-transient failure, not a double-forward rejection", err)
	}
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestBackgroundExpectationFollowsTheIntent pins that a statement prefix on
// a delegating background statement applies to the eventual operation
// outcome, not to the registration: a failing worker satisfies !, a
// succeeding worker violates it at the wait, and ? tolerates either.
func TestBackgroundExpectationFollowsTheIntent(t *testing.T) {
	newH := func(t *testing.T) *harness {
		h := newOperationHarness(t)
		mustRegister(t, h, "modifier", testscript.Command(
			testscript.CmdUsage{
				Summary: "invoke the named command",
				Args:    "<ignored> <command> [arg...]",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				if len(inv.Args) < 2 {
					return nil, testscript.ErrUsage
				}
				return nil, inv.Forward(testscript.Call{
					Name: inv.Args[1],
					Args: inv.Raw[2:],
				}).Err
			}),
		))
		mustRegister(t, h, "wait", testscript.Wait())
		mustRegister(t, h, "failingworker", testscript.Command(
			testscript.CmdUsage{
				Summary: "fail in the background",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				return func(context.Context) (string, string, error) {
					return "", "", testscript.OperationFailed(errors.New("worker boom"))
				}, nil
			}),
		))
		mustRegister(t, h, "idleworker", testscript.Command(
			testscript.CmdUsage{
				Summary: "succeed in the background",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				return func(context.Context) (string, string, error) {
					return "", "", nil
				}, nil
			}),
		))
		return h
	}

	// A failing worker satisfies the negated statement at the wait.
	h := newH(t)
	out := h.run(t, "! modifier x failingworker &f\nwait *f\n")
	if !strings.Contains(out, "[worker boom]") {
		t.Errorf("transcript = %q; want the reported worker failure", out)
	}

	// A succeeding worker violates it there.
	h = newH(t)
	err := h.runErr(t, "! modifier x idleworker &o\nwait *o\n")
	if !strings.Contains(err.Error(), "unexpected success") {
		t.Fatalf("error = %v; want the unexpected success reported", err)
	}

	// Either outcome is tolerated under ?.
	h = newH(t)
	out = h.run(t, "? modifier x failingworker &q\nwait *q\n")
	if !strings.Contains(out, "[worker boom]") {
		t.Errorf("transcript = %q; want the tolerated failure reported", out)
	}
}

// TestStateCancellationReachesOperations pins that canceling the state's
// base context stops running operations independently of CloseAndWait: the
// scope lineage watches propagate the cause, the disposal reports it rather
// than its own closing, and the teardown completes on the first attempt.
func TestStateCancellationReachesOperations(t *testing.T) {
	ctx, cancelCause := context.WithCancelCause(context.Background())
	h := newOperationHarnessContext(t, ctx)

	stopped := make(chan struct{})
	mustRegister(t, h, "stops", testscript.Command(
		testscript.CmdUsage{
			Summary: "stop when canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				close(stopped)
				return "", "", ctx.Err()
			}, nil
		}),
	))

	h.run(t, "stops &first\n")
	cancelCause(errors.New("shutting down"))
	// The task observed the cancellation: the lineage watcher propagated it
	// before any disposal walk ran.
	<-stopped

	var log bytes.Buffer
	err := h.state.CloseAndWait(&log)
	if err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("close = %v; want the propagated cause reported", err)
	}
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

// TestWaitRespectsInvocationContext pins that a wait interrupted by its
// invocation's deadline neither collects the operation nor cancels it: the
// interruption is an engine-classified failure, the name stays claimed, the
// operation keeps running, and a later wait completes it.
func TestWaitRespectsInvocationContext(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "boundedwait", testscript.Command(
		testscript.CmdUsage{
			Summary: "wait under a deadline",
			Args:    "wait [name...]",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(testscript.Call{
				Name: inv.Args[0],
				Args: inv.Raw[1:],
				Derive: func(p context.Context) (context.Context, context.CancelFunc) {
					return context.WithTimeout(p, 50*time.Millisecond)
				},
			})
			if res.Err == nil {
				return nil, errors.New("want the bounded wait to be interrupted")
			}
			h.appendLog("interrupted: " + res.Err.Error())
			return nil, nil
		}},
	))

	h.run(t, "worker &first\nboundedwait wait *first\nprobe first\ncancel *first\nwait *first\nprobe first\n")
	want := []string{
		"start first",
		`interrupted: testscript.txt:2: wait *first: wait for operation "first" was interrupted: context deadline exceeded`,
		"running first",
		"cause canceled by request",
		"unknown first",
	}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

// TestCollectedOperationUnderInheritedCapture pins that a supervising
// handler capturing a nested wait receives the collected operation output
// through the capture, without writes to the state's output buffers; the
// engine's background header stays in the log; and the collection is
// one-time: the name is released.
func TestCollectedOperationUnderInheritedCapture(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "emitter", testscript.Command(
		testscript.CmdUsage{
			Summary: "emit output in the background",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				return "emitted\n", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "inner", testscript.Command(
		testscript.CmdUsage{
			Summary: "start an emitter and wait for it",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Start(testscript.Call{Name: "emitter"}, "c").Err; err != nil {
				return nil, err
			}
			return nil, inv.Invoke(testscript.Call{Name: "wait", Args: []testscript.Arg{testscript.Literal("c")}}).Err
		}},
	))
	mustRegister(t, h, "supervise", testscript.Command(
		testscript.CmdUsage{
			Summary: "capture the nested execution",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(testscript.Call{Name: "inner", CaptureOutput: true})
			h.appendLog("captured:" + res.Stdout)
			return nil, res.Err
		}},
	))

	var log bytes.Buffer
	err := h.engine.Execute(h.state, "testscript.txt", bufio.NewReader(strings.NewReader("supervise\nwait *c\n")), &log)
	if err == nil || !strings.Contains(err.Error(), "unknown operation") {
		t.Fatalf("execute error = %v; want the released name reported", err)
	}
	if want := "captured:emitted\n"; !slices.Contains(h.log, want) {
		t.Errorf("log = %q; want it to contain %q", h.log, want)
	}
	if h.state.Stdout() != "" {
		t.Errorf("stdout buffer = %q; want it untouched by the capture", h.state.Stdout())
	}
	cerr := h.state.CloseAndWait(&log)
	if cerr != nil {
		t.Fatalf("close: %v", cerr)
	}
	if !strings.Contains(log.String(), "[background c completed]") {
		t.Errorf("log = %q; want the engine's background header", log.String())
	}
}

// TestWaitPrefersCompletion pins the interrupted wait's determinism: an
// operation completed under a spent waiting context is collected (both
// channels ready — completion wins), and an interrupted aggregate wait stops
// there, naming the operation it was interrupted on and leaving the rest
// untouched and collectable.
func TestWaitPrefersCompletion(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "idleworker", testscript.Command(
		testscript.CmdUsage{
			Summary: "succeed in the background",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				return "", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "sleeper", testscript.Command(
		testscript.CmdUsage{
			Summary: "run until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	// spentwait waits under a context that is spent at birth: every wait it
	// performs faces the both-ready case, so any collection proves that
	// completion wins.
	mustRegister(t, h, "spentwait", testscript.Command(
		testscript.CmdUsage{
			Summary: "wait under an already-expired context",
			Args:    "wait [name...]",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(testscript.Call{
				Name: inv.Args[0],
				Args: inv.Raw[1:],
				Derive: func(p context.Context) (context.Context, context.CancelFunc) {
					return context.WithDeadline(p, time.Now().Add(-time.Second))
				},
			})
			if res.Err != nil {
				return nil, fmt.Errorf("spent wait failed: %w", res.Err)
			}
			h.appendLog("spent-ok")
			return nil, nil
		}},
	))
	// syncdone blocks until the named operation's completion is observable,
	// without collecting it: the synchronization point that makes the
	// both-ready case deterministic.
	mustRegister(t, h, "syncdone", testscript.Command(
		testscript.CmdUsage{
			Summary: "block until the operation completes",
			Args:    "name",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			op, ok := inv.Operation(inv.Args[0])
			if !ok {
				return nil, testscript.ErrUsage
			}
			<-op.Done()
			return nil, nil
		}},
	))
	mustRegister(t, h, "boundedwait", testscript.Command(
		testscript.CmdUsage{
			Summary: "wait under a deadline",
			Args:    "wait [name...]",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(testscript.Call{
				Name: inv.Args[0],
				Args: inv.Raw[1:],
				Derive: func(p context.Context) (context.Context, context.CancelFunc) {
					return context.WithTimeout(p, 50*time.Millisecond)
				},
			})
			if res.Err == nil {
				return nil, errors.New("want the bounded wait to be interrupted")
			}
			h.appendLog("interrupted: " + res.Err.Error())
			return nil, nil
		}},
	))

	h.run(t, "sleeper &a\nidleworker &c\nsyncdone c\n"+
		"spentwait wait *c\n"+ // both ready: c is collected under the spent context
		"idleworker &e\nsyncdone e\nsleeper &d\n"+
		"boundedwait wait *a *e *d\n"+ // interrupts on a: e and d stay untouched
		"probe a\nprobe e\nprobe d\n"+
		"spentwait wait *e\n"+ // the skipped completed operation is still collectable
		"cancel *a\nwait *a\ncancel *d\nwait *d\n"+
		"probe a\nprobe d\n")
	want := []string{
		"spent-ok",
		`interrupted: testscript.txt:8: wait *a *e *d: wait for operation "a" was interrupted: context deadline exceeded`,
		"running a",
		"done e", // untouched by the interrupted aggregate: done, uncollected
		"running d",
		"spent-ok",
		"unknown a",
		"unknown d",
	}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

// TestDisposalInsideLiveCaptureKeepsSinkRouting pins that a scope disposed
// inside a still-live capture routes collected output to that capture: the
// capturing Result carries it, and the state's buffers stay untouched. Only
// a capture whose invocation has returned routes to the state.
func TestDisposalInsideLiveCaptureKeepsSinkRouting(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "emitter", testscript.Command(
		testscript.CmdUsage{
			Summary: "emit output in the background",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				return "emitted\n", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "inner", testscript.Command(
		testscript.CmdUsage{
			Summary: "scope an emitter and collect it at the scope's disposal",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				return inv.Start(testscript.Call{Scope: s, Name: "emitter"}, "c").Err
			})
		}},
	))
	mustRegister(t, h, "supervise", testscript.Command(
		testscript.CmdUsage{
			Summary: "capture the nested execution",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(testscript.Call{Name: "inner", CaptureOutput: true})
			h.appendLog("captured:" + res.Stdout)
			return nil, res.Err
		}},
	))

	out := h.run(t, "supervise\n")
	if want := "captured:emitted\n"; !slices.Contains(h.log, want) {
		t.Errorf("log = %q; want the live capture to carry the output", h.log)
	}
	// The output went to the capture: it is not routed to the state's log.
	if strings.Contains(out, "[stdout]") {
		t.Errorf("transcript = %q; want no state routing while the capture is live", out)
	}
	var log bytes.Buffer
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("close: %v", err)
	}
	if strings.Contains(log.String(), "emitted") {
		t.Errorf("log = %q; want no re-routed output at the disposal", log.String())
	}
}

// TestCloseAndWaitDuringExecutionIsRejected pins the host-boundary teardown
// contract: a handler calling CloseAndWait during active execution is
// rejected without touching the state, and the real teardown still works.
func TestCloseAndWaitDuringExecutionIsRejected(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "premature", testscript.Command(
		testscript.CmdUsage{
			Summary: "call CloseAndWait from a handler",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.State.CloseAndWait(io.Discard); err == nil ||
				!strings.Contains(err.Error(), "during active execution") {
				return nil, fmt.Errorf("CloseAndWait = %v; want the active-execution rejection", err)
			}
			h.appendLog("rejected")
			return nil, nil
		}},
	))
	mustRegister(t, h, "worker", testscript.Command(
		testscript.CmdUsage{
			Summary: "run in the background until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))

	h.run(t, "worker &first\npremature\ncancel *first\nwait *first\n")
	if !slices.Contains(h.log, "rejected") {
		t.Errorf("log = %q; want the rejection recorded", h.log)
	}
}

// TestCollectEvaluatesTheExpectation pins that a handler's direct Collect
// receives the verdict under the operation's recorded expectation: an
// absorbed failure returns nil, a violated negation returns the unexpected
// success, and a handler that propagates it fails the testscript.
func TestCollectEvaluatesTheExpectation(t *testing.T) {
	newH := func(t *testing.T) *harness {
		h := newOperationHarness(t)
		mustRegister(t, h, "idleworker", testscript.Command(
			testscript.CmdUsage{
				Summary: "succeed in the background",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				return func(context.Context) (string, string, error) {
					return "", "", nil
				}, nil
			}),
		))
		mustRegister(t, h, "failingworker", testscript.Command(
			testscript.CmdUsage{
				Summary: "fail in the background",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				return func(context.Context) (string, string, error) {
					return "", "", testscript.OperationFailed(errors.New("worker boom"))
				}, nil
			}),
		))
		mustRegister(t, h, "supcollect", testscript.Command(
			testscript.CmdUsage{
				Summary: "collect the named operation directly",
				Args:    "name",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				op, ok := inv.Operation(inv.Args[0])
				if !ok {
					return nil, testscript.ErrUsage
				}
				res, collectErr := op.Collect(context.Background())
				var verdict string
				if collectErr != nil {
					verdict = "collect failed: " + collectErr.Error()
				} else if res.Err == nil {
					verdict = "absorbed"
				} else {
					verdict = "violated: " + res.Err.Error()
				}
				h.appendLog(verdict)
				return nil, res.Err
			}},
		))
		return h
	}

	// An absorbed failure collects cleanly.
	h := newH(t)
	h.run(t, "! failingworker &f\nsupcollect f\n")
	if !slices.Contains(h.log, "absorbed") {
		t.Errorf("log = %q; want the absorbed verdict", h.log)
	}

	// A violated negation reports the unexpected success to the collector.
	h = newH(t)
	err := h.runErr(t, "! idleworker &s\nsupcollect s\n")
	if !strings.Contains(err.Error(), "unexpected success") {
		t.Fatalf("error = %v; want the violated negation", err)
	}
}

// TestDisposalCollectionRoutesToState pins that the disposal walk's
// collection of an operation whose capturing invocation has finished routes
// the output to the state's log instead of a dead capture.
func TestDisposalCollectionRoutesToState(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "emitter", testscript.Command(
		testscript.CmdUsage{
			Summary: "emit output in the background",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				return "emitted\n", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "inner", testscript.Command(
		testscript.CmdUsage{
			Summary: "start an emitter and leave it running",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Start(testscript.Call{Name: "emitter"}, "c").Err
		}},
	))
	mustRegister(t, h, "supervise", testscript.Command(
		testscript.CmdUsage{
			Summary: "capture the nested execution",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Invoke(testscript.Call{Name: "inner", CaptureOutput: true}).Err
		}},
	))

	var log bytes.Buffer
	if err := h.engine.Execute(
		h.state,
		"testscript.txt",
		bufio.NewReader(strings.NewReader("supervise\n")),
		&log,
	); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("close: %v", err)
	}
	for _, want := range []string{"[stdout]", "emitted\n"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log = %q; want it to contain %q", log.String(), want)
		}
	}
}

// TestStaleInvocationCannotRegisterOperations pins that a retained
// invocation whose scope has been disposed cannot register background work:
// the claim is rejected, so the disposal neither cancels nor reports
// invisible operations.
func TestStaleInvocationCannotRegisterOperations(t *testing.T) {
	h := newOperationHarness(t)
	var retained *testscript.Invocation
	mustRegister(t, h, "opener", testscript.Command(
		testscript.CmdUsage{
			Summary: "open a scope and retain an invocation from it",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				return inv.Invoke(
					testscript.Call{Scope: s, Name: "nest", Args: []testscript.Arg{testscript.Literal("retain")}},
				).Err
			})
		}},
	))
	mustRegister(t, h, "nest", testscript.Command(
		testscript.CmdUsage{
			Summary: "record the invocation and run a named command",
			Args:    "<command>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			if inv.Args[0] == "retain" {
				retained = inv
				return nil, nil
			}
			return nil, inv.Start(testscript.Call{Name: inv.Args[0]}, "late").Err
		}},
	))
	mustRegister(t, h, "usurp", testscript.Command(
		testscript.CmdUsage{
			Summary: "background work through the retained invocation",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := retained.Start(testscript.Call{Name: "worker"}, "late")
			if res.Err == nil {
				return nil, errors.New("want the stale invocation rejected")
			}
			h.appendLog("rejected: " + res.Err.Error())
			return nil, nil
		}},
	))

	h.run(t, "opener nest retain\nusurp\n")
	var rejected string
	for _, entry := range h.log {
		if strings.HasPrefix(entry, "rejected: ") {
			rejected = entry
		}
	}
	if !strings.Contains(rejected, "scope is closing") && !strings.Contains(rejected, "scope is disposed") {
		t.Errorf("rejected = %q; want the closed scope reported", rejected)
	}
	var log bytes.Buffer
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestBlockHeaderPrefixesAndLocations pins expectation prefixes, conditions,
// body-failure framing, and line accounting for blocks: a negated header
// applies to the supervising command, a condition guards the whole block, a
// body failure is framed with its own line, statements after the block keep
// their line numbers, and an unexpected block is rejected without running
// any body statement.
func TestBlockHeaderPrefixesAndLocations(t *testing.T) {
	newH := func(t *testing.T) *harness {
		h := newHarness(t, context.Background(), nil, nil)
		mustRegister(t, h, "blocky", &blockRecorder{h: h, times: 1})
		mustRegister(t, h, "boom", failCmd(errors.New("body boom")))
		return h
	}

	// A condition guards the whole block: the body does not run. [root] is
	// false in the test environment, so the block is skipped.
	h := newH(t)
	out := h.run(t, "[root] blocky do\nnote inside\nend\nnote after\n")
	if strings.Contains(out, "note inside") || !strings.Contains(out, "[condition not met]") {
		t.Errorf("transcript = %q; want the block guarded by the condition", out)
	}

	// A body failure is framed with the body statement's own line.
	h = newH(t)
	err := h.runErr(t, "blocky do\nboom\nend\n")
	if !strings.Contains(err.Error(), "testscript.txt:2: boom") {
		t.Fatalf("error = %v; want the body statement's line", err)
	}

	// Statements after the block keep their line accounting.
	h = newH(t)
	err = h.runErr(t, "blocky do\nend\nboom\n")
	if !strings.Contains(err.Error(), "testscript.txt:3: boom") {
		t.Fatalf("error = %v; want the following statement's line", err)
	}

	// A negated header applies to the supervising command's outcome.
	h = newH(t)
	err = h.runErr(t, "! blocky do\nend\n")
	if !strings.Contains(err.Error(), "unexpected success") {
		t.Fatalf("error = %v; want the negation applied to the supervisor", err)
	}

	// An unexpected block is rejected before any body statement runs:
	// nothing executed.
	h = newH(t)
	err = h.runErr(t, "note hi do\nboom\nend\n")
	if !strings.Contains(err.Error(), "command does not accept a block") {
		t.Fatalf("error = %v; want the unexpected block rejected", err)
	}
	if len(h.log) != 0 {
		t.Errorf("log = %q; want no side effects before the rejection", h.log)
	}
}

// TestBlockHeaderClaimCollision pins that a name claimed by a background
// block header is taken for its body: a body statement claiming the same
// name is a collision, not a silent overwrite of the header's claim.
func TestBlockHeaderClaimCollision(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "worker", testscript.Command(
		testscript.CmdUsage{
			Summary: "run in the background until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	mustRegister(t, h, "withclaim", testscript.Command(
		testscript.CmdUsage{
			Summary: "background block header claiming a name",
			Block:   "<action...>",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				return inv.Invoke(testscript.Call{Scope: s, Block: inv.Block()}).Err
			})
		}),
	))

	err := h.runErr(t, "withclaim &op do\nworker &op\nend\n")
	if !strings.Contains(err.Error(), "already used by an unfinished operation") {
		t.Fatalf("error = %v; want the header's claim taken", err)
	}
	// The failed body claim released cleanly: the disposal sees nothing.
	var log bytes.Buffer
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestBlockClaimTransferAndDepth pins the claim chain's transfer and depth
// semantics: a delegating forward transfers the header's claim to the nested
// registration (composition), a claim of a different name composes at depth,
// a name claimed by an enclosing header still collides from a nested body,
// and a collected claim releases its name for reuse.
func TestBlockClaimTransferAndDepth(t *testing.T) {
	newH := func(t *testing.T) *harness {
		h := newOperationHarness(t)
		mustRegister(t, h, "wait", testscript.Wait())
		mustRegister(t, h, "worker", testscript.Command(
			testscript.CmdUsage{
				Summary: "run in the background until canceled",
				Block:   "<action...>",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				return func(ctx context.Context) (string, string, error) {
					<-ctx.Done()
					return "", "", ctx.Err()
				}, nil
			}),
		))
		mustRegister(t, h, "note", testscript.Command(
			testscript.CmdUsage{
				Summary: "record the argument",
				Args:    "what",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				h.appendLog(inv.Args[0])
				return nil, nil
			}},
		))
		mustRegister(t, h, "nested", testscript.Command(
			testscript.CmdUsage{
				Summary: "run the block in a nested scope",
				Block:   "<action...>",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				return nil, inv.InScope(func(s *testscript.Scope) error {
					return inv.Invoke(testscript.Call{Scope: s, Block: inv.Block()}).Err
				})
			}),
		))
		// A forwarding modifier that carries the block and the background
		// intent, overriding the harness default.
		mustRegister(t, h, "modifier", testscript.Command(
			testscript.CmdUsage{
				Summary: "invoke the named command",
				Args:    "<command> [arg...]",
				Block:   "<action...>",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				return nil, inv.Forward(testscript.Call{
					Name:  inv.Args[0],
					Args:  inv.Raw[1:],
					Block: inv.Block(),
				}).Err
			}),
		))
		return h
	}

	// A delegating forward transfers the header's claim: composition holds
	// — no collision, the nested worker starts, and cancel/wait resolve it.
	h := newH(t)
	h.run(t, "modifier worker &first do\nend\ncancel *first\nwait *first\n")

	// At depth two, a name claimed by an enclosing header still collides
	// from the nested body.
	h = newH(t)
	err := h.runErr(t, "nested &op do\nnested do\nworker &op\nend\nend")
	if !strings.Contains(err.Error(), "already used by an unfinished operation") {
		t.Fatalf("error = %v; want the depth-two collision", err)
	}

	// A collected claim releases its name for reuse: the body reclaims it
	// after the transferred registration was collected.
	h = newH(t)
	mustRegister(t, h, "delegate", testscript.Command(
		testscript.CmdUsage{
			Summary: "forward the intent, then run the block",
			Args:    "<command>",
			Block:   "<action...>",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Forward(testscript.Call{Name: inv.Args[0]}).Err; err != nil {
				return nil, err
			}
			return nil, inv.InvokeBlock().Err
		}),
	))
	// The body cancels and collects the transferred registration before
	// reclaiming the name: the collected claim no longer takes it.
	h.run(t, "delegate worker &a do\ncancel *a\nwait *a\nworker &a\ncancel *a\nwait *a\nend\n")
}

// TestCaptureClosedOnPanic pins that a capture closes even when the captured
// dispatch panics: an operation started under it is collected at the
// disposal with its output routed to the state, not dropped into the dead
// capture.
func TestCaptureClosedOnPanic(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "emitter", testscript.Command(
		testscript.CmdUsage{
			Summary: "emit output in the background",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				return "emitted\n", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "paniccap", testscript.Command(
		testscript.CmdUsage{
			Summary: "capture a nested execution that panics",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			func() {
				defer func() {
					if r := recover(); r != nil {
						h.appendLog("recovered")
					}
				}()
				_ = inv.Invoke(testscript.Call{Name: "innerpanic", CaptureOutput: true})
			}()
			return nil, nil
		}},
	))
	mustRegister(t, h, "innerpanic", testscript.Command(
		testscript.CmdUsage{
			Summary: "start an emitter and panic",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Start(testscript.Call{Name: "emitter"}, "c").Err; err != nil {
				return nil, err
			}
			panic("captured explosion")
		}},
	))

	var log bytes.Buffer
	if err := h.engine.Execute(
		h.state,
		"testscript.txt",
		bufio.NewReader(strings.NewReader("paniccap\n")),
		&log,
	); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !slices.Contains(h.log, "recovered") {
		t.Errorf("log = %q; want the handler's recovery recorded", h.log)
	}
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("close: %v", err)
	}
	for _, want := range []string{"[stdout]", "emitted\n"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log = %q; want it to contain %q", log.String(), want)
		}
	}
}

// TestTeardownOrdering pins the lifecycle contract: owned operations are
// canceled, they terminate, and only then do the scope's cleanups run.
func TestTeardownOrdering(t *testing.T) {
	h := newOperationHarness(t)
	var order []string
	mustRegister(t, h, "resource", testscript.Command(
		testscript.CmdUsage{
			Summary: "open a resource, start an operation using it, close after",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				if err := s.OnCleanup(func(context.Context) error {
					order = append(order, "close")
					return nil
				}); err != nil {
					return err
				}
				return inv.Start(testscript.Call{Scope: s, Name: "user"}, "").Err
			})
		}},
	))
	mustRegister(t, h, "user", testscript.Command(
		testscript.CmdUsage{
			Summary: "use the resource until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			ctx := inv.Context()
			return func(context.Context) (string, string, error) {
				<-ctx.Done()
				order = append(order, "user done")
				return "", "", ctx.Err()
			}, nil
		}),
	))

	// The scope disposal cancels the operation; the cleanup runs only after
	// the operation has terminated. The uncollected disposal cancellation
	// fails the testscript.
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
	mustRegister(t, h, "stuck", testscript.Command(
		testscript.CmdUsage{
			Summary: "ignore cancellation until released",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				<-release
				record("terminated")
				return "", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "scopedstuck", testscript.Command(
		testscript.CmdUsage{
			Summary: "scope with the stuck operation and a cleanup",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				if err := s.OnCleanup(func(context.Context) error {
					record("cleanup")
					return nil
				}); err != nil {
					return err
				}
				return inv.Start(testscript.Call{Scope: s, Name: "stuck"}, "").Err
			})
		}},
	))

	var log bytes.Buffer
	err := h.engine.Execute(h.state, "testscript.txt", bufio.NewReader(strings.NewReader("scopedstuck\n")), &log)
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

	if err := h.state.CloseAndWait(&log); !errors.Is(err, testscript.ErrShutdownIncomplete) {
		t.Errorf("close while operation is blocked = %v; want ErrShutdownIncomplete", err)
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
	mustRegister(t, h, "stuck", testscript.Command(
		testscript.CmdUsage{
			Summary: "ignore cancellation until released",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				<-release
				return "", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "scopedstuck", testscript.Command(
		testscript.CmdUsage{
			Summary: "scope with the stuck operation",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				return inv.Start(testscript.Call{Scope: s, Name: "stuck"}, "").Err
			})
		}},
	))
	stopped := make(chan struct{})
	mustRegister(t, h, "stops", testscript.Command(
		testscript.CmdUsage{
			Summary: "stop when canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				close(stopped)
				return "", "", ctx.Err()
			}, nil
		}),
	))

	var log bytes.Buffer
	err := h.engine.Execute(
		h.state,
		"testscript.txt",
		bufio.NewReader(strings.NewReader("stops &top\nscopedstuck\n")),
		&log,
	)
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
	mustRegister(t, h, "bounded", testscript.Command(
		testscript.CmdUsage{
			Summary: "derive a deadline for a background worker and join it",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Start(testscript.Call{
				Name: inv.Args[0],
				Derive: func(p context.Context) (context.Context, context.CancelFunc) {
					return context.WithTimeout(p, 50*time.Millisecond)
				},
			}, "dl").Err; err != nil {
				return nil, err
			}
			// join the operation and collect it: the deadline error surfaces
			// here and the name is released
			op, ok := inv.Operation("dl")
			if !ok {
				return nil, errors.New("operation dl missing")
			}
			res, _ := op.Collect(context.Background())
			return nil, res.Err
		}},
	))
	mustRegister(t, h, "deadlinecheck", testscript.Command(
		testscript.CmdUsage{
			Summary: "record the invocation deadline",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			d, ok := inv.Context().Deadline()
			sawDeadline = ok && !d.IsZero()
			ctx := inv.Context()
			return func(context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))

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
	mustRegister(t, h, "panicky", testscript.Command(
		testscript.CmdUsage{
			Summary: "scope with a panicking cleanup and a later one",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				if err := s.OnCleanup(func(context.Context) error {
					panic("cleanup exploded")
				}); err != nil {
					return err
				}
				if err := s.OnCleanup(func(context.Context) error {
					h.appendLog("later cleanup ran")
					return nil
				}); err != nil {
					return err
				}
				return nil
			})
		}},
	))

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
			s, err := testscript.NewState(context.Background(), t.TempDir(), nil)
			if err != nil {
				t.Error(err)
				return
			}
			text := "worker &w\ncancel *w\nwait *w\n"
			if err := engine.Execute(
				s,
				"testscript.txt",
				bufio.NewReader(strings.NewReader(text)),
				io.Discard,
			); err != nil {
				t.Errorf("execute: %v", err)
			}
		}()
	}
	wg.Wait()
}

// newOperationEngine returns an engine shared by concurrent scripts, with
// the worker command registered once before any execution.
func newOperationEngine(t *testing.T) *testscript.Engine {
	engine := testscript.NewEngine()
	if err := engine.Register("worker", testscript.Command(
		testscript.CmdUsage{
			Summary: "worker",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			ctx := inv.Context()
			return func(context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	)); err != nil {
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
	mustRegister(t, h, "selfcancel", testscript.Command(
		testscript.CmdUsage{
			Summary: "fail with context.Canceled independently",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			// fails on its own after a short delay: no cancellation is ever
			// requested for this operation
			return func(context.Context) (string, string, error) {
				<-time.After(50 * time.Millisecond)
				return "", "", fmt.Errorf("inner: %w", context.Canceled)
			}, nil
		}),
	))

	err := h.runErr(t, "selfcancel &x\nwait *x\n")
	if !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("error = %v; want the independent failure preserved", err)
	}
}

// TestPanickingBackgroundTaskIsReported pins that a panicking task is a
// programming defect, not an expected operation failure: the engine recovers
// it — the process survives, the operation completes, its waiters are
// released — and reports an engine-classified failure carrying the panic
// value and stack, which no expectation absorbs.
func TestPanickingBackgroundTaskIsReported(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "panictask", testscript.Command(
		testscript.CmdUsage{
			Summary: "panic in the background",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				panic("background explosion")
			}, nil
		}),
	))

	err := h.runErr(t, "panictask &p\nwait *p\n")
	for _, want := range []string{
		"operation panicked",
		"background explosion",
		"runtime/debug",           // the stack of the panicking task
		"TestPanickingBackground", // ...
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v; want it to mention %q", err, want)
		}
	}
	// The panic is engine-classified: no expectation absorbs it.
	h = newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "panictask", testscript.Command(
		testscript.CmdUsage{
			Summary: "panic in the background",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				panic("background explosion")
			}, nil
		}),
	))
	var log bytes.Buffer
	err = h.engine.Execute(
		h.state,
		"testscript.txt",
		bufio.NewReader(strings.NewReader("? panictask &p\nwait *p\n")),
		&log,
	)
	if err == nil || !strings.Contains(err.Error(), "operation panicked") {
		t.Fatalf("execute error = %v; want the panic to stay terminal under ?", err)
	}
	// The failed wait already collected the outcome: the disposal is clean.
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestFailedForwardKeepsTheReservation pins that a forward whose nested
// command fails does not release the reserving statement's operation: the
// delegating command can retry the forward or fall back to its own task.
func TestFailedForwardKeepsTheReservation(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "worker", testscript.Command(
		testscript.CmdUsage{
			Summary: "run in the background until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	mustRegister(t, h, "failing", testscript.Command(
		testscript.CmdUsage{
			Summary: "fail inside Run",
		},
		testscript.Both(func(*testscript.Invocation) (testscript.Task, error) {
			return nil, errors.New("no work")
		}),
	))

	// A retry after a failed forward is legitimate.
	mustRegister(t, h, "retryforward", testscript.Command(
		testscript.CmdUsage{
			Summary: "forward, then retry once",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Forward(testscript.Call{Name: "failing"})
			if res.Err == nil {
				return nil, res.Err
			}
			return nil, inv.Forward(testscript.Call{Name: "worker"}).Err
		}),
	))
	h.run(t, "retryforward &op\nprobe op\ncancel *op\nwait *op\nprobe op\n")
	if want := []string{"running op", "unknown op"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("retry log = %q; want the probe to see exactly one worker behind the retried forward", h.log)
	}

	// A handler declaring both capabilities falls back to its own task.
	h = newOperationHarness(t)
	mustRegister(t, h, "worker", testscript.Command(
		testscript.CmdUsage{
			Summary: "run in the background until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	mustRegister(t, h, "failing", testscript.Command(
		testscript.CmdUsage{
			Summary: "fail inside Run",
		},
		testscript.Both(func(*testscript.Invocation) (testscript.Task, error) {
			return nil, errors.New("no work")
		}),
	))
	mustRegister(t, h, "fallbackforward", testscript.Command(
		testscript.CmdUsage{
			Summary: "forward, then fall back to its own worker",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Forward(testscript.Call{Name: "failing"})
			if res.Err == nil {
				return nil, res.Err
			}
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	h.run(t, "fallbackforward &op\nprobe op\ncancel *op\nwait *op\nprobe op\n")
	if want := []string{"running op", "unknown op"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("fallback log = %q; want the probe to see the handler's own worker behind the reservation", h.log)
	}
}

// TestExecutionModeMatrix pins what the structural handlers permit: a
// command without a Background handler cannot serve a background statement
// and vice versa — usage-classified, before the handler runs — a background
// handler answering without a task must satisfy the reservation or the
// intent is reported as discarded, and returning a task needs no
// declaration.
func TestExecutionModeMatrix(t *testing.T) {
	// A command without a Background handler cannot serve a background
	// statement: nothing in the handler has executed.
	h := newOperationHarness(t)
	mustRegister(t, h, "fgonly", testscript.Command(
		testscript.CmdUsage{Summary: "foreground only"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			h.appendLog("fg ran")
			return nil
		})}))
	err := h.runErr(t, "fgonly &op\n")
	if !errors.Is(err, testscript.ErrUsage) || !strings.Contains(err.Error(), "command cannot be run in background") {
		t.Fatalf("error = %v; want the foreground-only command rejected in the background", err)
	}
	if slices.Contains(h.log, "fg ran") {
		t.Errorf("log = %q; want the handler not to run", h.log)
	}

	// A command without a Foreground handler cannot serve a foreground
	// statement.
	h = newOperationHarness(t)
	mustRegister(t, h, "bgonly", testscript.Command(
		testscript.CmdUsage{Summary: "background only"},
		testscript.Handlers{Background: func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) { return "", "", nil }, nil
		}}))
	err = h.runErr(t, "bgonly\n")
	if !errors.Is(err, testscript.ErrUsage) || !strings.Contains(err.Error(), "command cannot be run in foreground") {
		t.Fatalf("error = %v; want the background-only command rejected in the foreground", err)
	}

	// A background handler answering without a task must satisfy the
	// reservation: a silent handler reports the intent as discarded.
	h = newOperationHarness(t)
	mustRegister(t, h, "silent", testscript.Command(
		testscript.CmdUsage{Summary: "answer without a task"},
		testscript.Handlers{Background: testscript.Inline(func(inv *testscript.Invocation) error { return nil })}))
	err = h.runErr(t, "silent &op\n")
	if !strings.Contains(err.Error(), "the command discarded the background intent") {
		t.Fatalf("error = %v; want the silent background handler reported", err)
	}

	// A command serving both modes answers inline in the foreground and
	// initiates the reserved operation in the background.
	h = newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "dual", testscript.Command(
		testscript.CmdUsage{Summary: "answer inline or initiate"},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if inv.Background {
				return func(ctx context.Context) (string, string, error) {
					<-ctx.Done()
					return "", "", ctx.Err()
				}, nil
			}
			return testscript.Inline(func(inv *testscript.Invocation) error {
				h.appendLog("inline ran")
				return nil
			})(inv)
		})))
	h.run(t, "dual\n")
	if want := []string{"inline ran"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
	h.run(t, "dual &x\nprobe x\ncancel *x\nwait *x\n")
	if want := []string{"inline ran", "running x"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestRefineRestoresAfterFailedForward pins that a failed forward's
// derivation does not contaminate the fallback task: the fallback runs under
// the reservation's own context, and the refinement is released.
func TestRefineRestoresAfterFailedForward(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "worker", testscript.Command(
		testscript.CmdUsage{
			Summary: "run in the background until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	mustRegister(t, h, "failing", testscript.Command(
		testscript.CmdUsage{
			Summary: "require the derivation, then fail",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if inv.Context().Value(refinedKey{}) == nil {
				return nil, errors.New("forward missing derivation")
			}
			if err := inv.OnCleanup(func(ctx context.Context) error {
				// The cleanup context carries the attempt's derivation and
				// is not canceled by the failed attempt's cancellation.
				if v, _ := ctx.Value(refinedKey{}).(string); v != "refined" {
					h.appendLog("cleanup missing derivation")
					return nil
				}
				if ctx.Err() != nil {
					h.appendLog("cleanup saw canceled ctx")
					return nil
				}
				h.appendLog("cleanup saw derivation")
				return nil
			}); err != nil {
				return nil, err
			}
			return nil, errors.New("no work")
		}),
	))
	mustRegister(t, h, "fallbackforward", testscript.Command(
		testscript.CmdUsage{
			Summary: "forward under a derivation, then fall back",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Forward(testscript.Call{
				Name: "failing",
				Derive: func(parent context.Context) (context.Context, context.CancelFunc) {
					return context.WithValue(parent, refinedKey{}, "refined"), func() {}
				},
			})
			if res.Err == nil || !strings.Contains(res.Err.Error(), "no work") {
				return nil, fmt.Errorf("the forward did not run under the derivation: %v", res.Err)
			}
			return func(ctx context.Context) (string, string, error) {
				if ctx.Value(refinedKey{}) != nil {
					return "", "", errors.New("the fallback inherited the failed forward's context")
				}
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	h.run(t, "fallbackforward &op\nprobe op\ncancel *op\nwait *op\nprobe op\n")
	want := []string{"running op", "unknown op"}
	if !slices.Contains(h.log, "cleanup saw derivation") || slices.Contains(h.log, "cleanup missing derivation") ||
		slices.Contains(h.log, "cleanup saw canceled ctx") {
		t.Errorf("log = %q; want the attempt cleanup to observe the derivation on an uncancelable context", h.log)
	}
	if len(h.log) != 1+len(want) || strings.Join(h.log[1:], "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want the derivation observed, then %q", h.log, want)
	}
}

// TestCanceledReservationAllowsFreshForward pins that a handler may discard
// its reservation with an explicit cancel and satisfy the intent with a
// fresh forward: a discarded reservation is not a started operation.
func TestCanceledReservationAllowsFreshForward(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "worker", testscript.Command(
		testscript.CmdUsage{
			Summary: "run in the background until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	mustRegister(t, h, "restart", testscript.Command(
		testscript.CmdUsage{
			Summary: "discard the reservation, then forward fresh",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if op, ok := inv.Operation(inv.OperationName); ok {
				op.Cancel()
			}
			return nil, inv.Forward(testscript.Call{Name: "worker"}).Err
		}),
	))
	h.run(t, "restart &op\nprobe op\ncancel *op\nwait *op\nprobe op\n")
	if want := []string{"running op", "unknown op"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want exactly one worker behind the fresh forward", h.log)
	}
}

// TestReplacementScoping pins the boundaries of a fresh forward replacing a
// discarded reservation: the replacement carries the reserved name
// structurally — a forward cannot rename it — and once the replacement
// started, the satisfied intent rejects any further forward.
func TestReplacementScoping(t *testing.T) {
	worker := testscript.Command(
		testscript.CmdUsage{
			Summary: "run in the background until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	)

	// A replacement keeps the reserved name: the handler cannot rename it.
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "worker", worker)
	mustRegister(t, h, "replace", testscript.Command(
		testscript.CmdUsage{
			Summary: "discard the reservation, then forward fresh",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if op, ok := inv.Operation(inv.OperationName); ok {
				op.Cancel()
			}
			return nil, inv.Forward(testscript.Call{Name: "worker"}).Err
		}),
	))
	h.run(t, "replace &op\ncancel *op\nwait *op\n")

	// Once the replacement started, the intent is satisfied exactly once:
	// another forward is rejected. The started replacement is a live
	// operation: the failed statement leaves it to the disposal, which
	// cancels and reports it.
	h = newOperationHarness(t)
	mustRegister(t, h, "worker", worker)
	mustRegister(t, h, "twice", testscript.Command(
		testscript.CmdUsage{
			Summary: "replace the reservation, then forward again",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if op, ok := inv.Operation(inv.OperationName); ok {
				op.Cancel()
			}
			if err := inv.Forward(testscript.Call{Name: "worker"}).Err; err != nil {
				return nil, err
			}
			return nil, inv.Forward(testscript.Call{Name: "worker"}).Err
		}),
	))
	var scriptLog bytes.Buffer
	execErr := h.engine.Execute(
		h.state,
		"testscript.txt",
		bufio.NewReader(strings.NewReader("twice &op\n")),
		&scriptLog,
	)
	if execErr == nil || !strings.Contains(execErr.Error(), "the background intent has already been satisfied") {
		t.Fatalf("execute = %v; want the second forward rejected", execErr)
	}
	closeErr := h.state.CloseAndWait(io.Discard)
	if closeErr == nil || !strings.Contains(closeErr.Error(), "canceled by scope is closing") {
		t.Fatalf("close = %v; want the live replacement reported by the disposal", closeErr)
	}
}

// TestReplacementInheritsTheIntent pins that a replacement is evaluated
// under the reserving statement's expectation: a `!` statement's
// replacement may fail, and an unexpecting statement's replacement failing
// surfaces at the teardown.
func TestReplacementInheritsTheIntent(t *testing.T) {
	failingWorker := func() testscript.Cmd {
		return testscript.Command(
			testscript.CmdUsage{
				Summary: "fail immediately in the background",
			},
			testscript.Both(func(*testscript.Invocation) (testscript.Task, error) {
				return func(context.Context) (string, string, error) {
					return "", "", testscript.OperationFailed(errors.New("boom"))
				}, nil
			}),
		)
	}
	restart := testscript.Command(
		testscript.CmdUsage{
			Summary: "discard the reservation, then forward fresh",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if op, ok := inv.Operation(inv.OperationName); ok {
				op.Cancel()
			}
			return nil, inv.Forward(testscript.Call{Name: "worker"}).Err
		}),
	)

	h := newOperationHarness(t)
	mustRegister(t, h, "worker", failingWorker())
	mustRegister(t, h, "restart", restart)
	h.run(t, "! restart &op\n")
	if err := h.state.CloseAndWait(io.Discard); err != nil {
		t.Fatalf("close: %v", err)
	}

	h = newOperationHarness(t)
	mustRegister(t, h, "worker", failingWorker())
	mustRegister(t, h, "restart", restart)
	h.run(t, "restart &op\n")
	err := h.state.CloseAndWait(io.Discard)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("close = %v; want the replacement's unexpected failure", err)
	}
}

// TestReservedOperationLifecycle pins the reservation lifecycle: a forward
// keeps the reserved name, a reserved operation fails waits instead of
// deadlocking, canceling a reserved operation frees the name, and a
// reservation stranded by a panicking handler is released at the disposal.
func TestReservedOperationLifecycle(t *testing.T) {
	// A forward keeps the reserved name: the operation is reachable under
	// the reserving statement's claim.
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "worker", testscript.Command(
		testscript.CmdUsage{
			Summary: "run in the background until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	mustRegister(t, h, "renamer", testscript.Command(
		testscript.CmdUsage{
			Summary: "forward to the named command",
			Block:   "<action...>",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Forward(testscript.Call{Name: "worker"}).Err
		}),
	))
	h.run(t, "renamer &first do\nend\ncancel *first\nwait *first\n")

	// A reserved operation fails waits instead of deadlocking: the waiting
	// statement runs inside the reserving command, so the operation cannot
	// start until the handler returns.
	h = newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "selfwait", testscript.Command(
		testscript.CmdUsage{
			Summary: "wait for this statement's reserved operation",
			Block:   "<action...>",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			op, ok := inv.Operation(inv.OperationName)
			if !ok {
				return nil, errors.New("reservation missing")
			}
			_, err := op.Wait(context.Background())
			return nil, err
		}),
	))
	// A background block header reserves its operation; waiting for a
	// reserved operation fails deterministically instead of deadlocking
	// (its initiation depends on the handler returning).
	err := h.runErr(t, "selfwait &me do\nend\n")
	if !strings.Contains(err.Error(), "has not been started") {
		t.Fatalf("error = %v; want the reserved-operation wait refused", err)
	}

	// A handler that recovers a panic that crossed the reservation: the
	// intent is discarded (the statement fails), and the started worker
	// stays owned and reported at the disposal.
	h = newOperationHarness(t)
	mustRegister(t, h, "worker", testscript.Command(
		testscript.CmdUsage{
			Summary: "run in the background until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	mustRegister(t, h, "stranded", testscript.Command(
		testscript.CmdUsage{
			Summary: "start a worker and panic",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			defer func() {
				if r := recover(); r != nil {
					h.appendLog("recovered")
				}
			}()
			if err := inv.Forward(testscript.Call{Name: "worker"}).Err; err != nil {
				return nil, err
			}
			panic("handler panicked after reserving")
		}),
	))

	// A handler that recovers a panic that crossed a delegated forward:
	// the forward already started the operation — the intent is satisfied —
	// and the worker stays owned and reported at the disposal.
	h.run(t, "stranded &s\n")
	if !slices.Contains(h.log, "recovered") {
		t.Errorf("log = %q; want the handler's recovery recorded", h.log)
	}
	var log bytes.Buffer
	cerr := h.state.CloseAndWait(&log)
	if cerr == nil || !strings.Contains(cerr.Error(), `"s"`) {
		t.Fatalf("close = %v; want the started worker reported", cerr)
	}
}

// TestOperationResource pins the publication contract: a background
// statement's handler publishes synchronously during initiation, the next
// statement observes the value without waiting for the background goroutine,
// and the collected operation releases its name. The value's own
// unavailability after completion is pinned below through a retained
// handle.
func TestOperationResource(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "cancel", testscript.Cancel())
	type session struct{ name string }
	mustRegister(t, h, "openres", testscript.Command(
		testscript.CmdUsage{
			Summary: "publish a session resource",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			res := &session{name: inv.OperationName}
			if err := inv.Publish(res); err != nil {
				return nil, err
			}
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	mustRegister(t, h, "peek", testscript.Command(
		testscript.CmdUsage{
			Summary: "read the published resource",
			Args:    "name",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			op, ok := inv.Operation(inv.Args[0])
			if !ok {
				return nil, errors.New("operation missing")
			}
			v, ok := op.Resource()
			if !ok {
				return nil, errors.New("resource unavailable")
			}
			h.appendLog("peek " + v.(*session).name)
			return nil, nil
		}},
	))

	h.run(t, "openres &s\npeek s\n")
	if want := []string{"peek s"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want the resource observed by the next statement", h.log)
	}

	// After the operation completes and is collected, the value is gone.
	h.run(t, "cancel *s\nwait *s\n")
	err := h.runErr(t, "peek s\n")
	if !strings.Contains(err.Error(), "operation missing") {
		t.Fatalf("error = %v; want the collected operation unknown", err)
	}

	// A retained handle reports the value as unavailable after completion.
	h = newOperationHarness(t)
	var retained *testscript.Operation
	mustRegister(t, h, "openres", testscript.Command(
		testscript.CmdUsage{
			Summary: "publish and retain",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Publish(&session{name: "r"}); err != nil {
				return nil, err
			}
			retained, _ = inv.Operation(inv.OperationName)
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	mustRegister(t, h, "peekretained", testscript.Command(
		testscript.CmdUsage{
			Summary: "read the retained operation's resource",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			_, ok := retained.Resource()
			h.appendLog(fmt.Sprintf("available=%v", ok))
			return nil, nil
		}},
	))

	h.run(t, "openres &r\npeekretained\n")
	if want := []string{"available=true"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want the resource available while running", h.log)
	}
	h.run(t, "cancel *r\nwait *r\npeekretained\n")
	if want := []string{"available=true", "available=false"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want the resource gone after completion", h.log)
	}
}

// TestPublishRejections pins the publication guards: a foreground invocation
// has no reservation to publish into, a double publication is rejected, and
// publishing into a discarded reservation fails without leaking the value.
func TestPublishRejections(t *testing.T) {
	publishH := newOperationHarness(t)
	mustRegister(t, publishH, "publish", testscript.Command(
		testscript.CmdUsage{
			Summary: "publish in the foreground",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Publish("x")
		}},
	))
	err := publishH.runErr(t, "publish\n")
	if !strings.Contains(err.Error(), "no background reservation to publish into") {
		t.Fatalf("error = %v; want the foreground publication rejected", err)
	}

	// A second publication on the same operation is rejected.
	h := newOperationHarness(t)
	mustRegister(t, h, "twice", testscript.Command(
		testscript.CmdUsage{
			Summary: "publish twice",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Publish("first"); err != nil {
				return nil, err
			}
			return nil, inv.Publish("second")
		}),
	))
	err = h.runErr(t, "twice &t\n")
	if !strings.Contains(err.Error(), "already published a value") {
		t.Fatalf("error = %v; want the double publication rejected", err)
	}
	if err2 := h.state.CloseAndWait(io.Discard); err2 != nil {
		t.Fatalf("close: %v", err2)
	}

	// A discarded reservation is no longer pending: the late publication
	// fails and the value never becomes observable.
	discardH := newOperationHarness(t)
	mustRegister(t, discardH, "discarder", testscript.Command(
		testscript.CmdUsage{
			Summary: "cancel the reservation, then publish",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if op, ok := inv.Operation(inv.OperationName); ok {
				op.Cancel()
			}
			return nil, inv.Publish("late")
		}),
	))
	err = discardH.runErr(t, "discarder &d\n")
	if !strings.Contains(err.Error(), "no longer pending") {
		t.Fatalf("error = %v; want the discarded reservation's publication rejected", err)
	}
	if err2 := discardH.state.CloseAndWait(io.Discard); err2 != nil {
		t.Fatalf("close: %v", err2)
	}
}

// TestPublishFailedInitiation pins the rollback contract: a producer that
// publishes and then fails initiation leaves nothing published — the
// reservation is released, the producer closes the value on its own error
// path, and a tolerable failure lets the same script observe the engine's
// rollback through a retained handle.
func TestPublishFailedInitiation(t *testing.T) {
	type res struct{ name string }
	var closed []string
	var retained *testscript.Operation
	h := newOperationHarness(t)
	mustRegister(t, h, "openres", testscript.Command(
		testscript.CmdUsage{
			Summary: "publish, then fail initiation",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			r := &res{name: "lost"}
			if err := inv.Publish(r); err != nil {
				return nil, err
			}
			retained, _ = inv.Operation(inv.OperationName)
			closed = append(closed, r.name)
			return nil, testscript.OperationFailed(errors.New("open failed after publishing"))
		}),
	))
	mustRegister(t, h, "peeklost", testscript.Command(
		testscript.CmdUsage{
			Summary: "read the retained operation's resource",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			_, ok := retained.Resource()
			if ok {
				return nil, errors.New("the failed producer's value is still published")
			}
			h.appendLog("rolled back")
			return nil, nil
		}},
	))

	// The tolerable failure lets the script continue: the engine's rollback
	// is observable in the same script.
	h.run(t, "? openres &lost\npeeklost\n")
	if len(closed) != 1 || closed[0] != "lost" {
		t.Errorf("closed = %v; want the producer to have closed its resource", closed)
	}
	if want := []string{"rolled back"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want the engine's rollback observed", h.log)
	}
	if err := h.state.CloseAndWait(io.Discard); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestPublishForwardFailureRollsBack pins the continuation-path rollback: a
// producer that publishes and then fails behind a delegating modifier leaves
// the reservation unpublished — a fallback task's operation serves no value,
// and a retrying publisher may publish anew.
func TestPublishForwardFailureRollsBack(t *testing.T) {
	type res struct{ name string }
	newH := func(t *testing.T) *harness {
		h := newOperationHarness(t)
		mustRegister(t, h, "wait", testscript.Wait())
		mustRegister(t, h, "worker", testscript.Command(
			testscript.CmdUsage{
				Summary: "run in the background until canceled",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				return func(ctx context.Context) (string, string, error) {
					<-ctx.Done()
					return "", "", ctx.Err()
				}, nil
			}),
		))
		mustRegister(t, h, "producer", testscript.Command(
			testscript.CmdUsage{
				Summary: "publish the dead resource, then fail",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				if err := inv.Publish(&res{name: "dead"}); err != nil {
					return nil, err
				}
				return nil, errors.New("no work")
			}),
		))
		mustRegister(t, h, "freshproducer", testscript.Command(
			testscript.CmdUsage{
				Summary: "publish the fresh resource",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				if err := inv.Publish(&res{name: "fresh"}); err != nil {
					return nil, err
				}
				return func(ctx context.Context) (string, string, error) {
					<-ctx.Done()
					return "", "", ctx.Err()
				}, nil
			}),
		))
		mustRegister(t, h, "chain", testscript.Command(
			testscript.CmdUsage{
				Summary: "forward to each named command in turn",
				Args:    "<command>...",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				for _, name := range inv.Args {
					if res := inv.Forward(testscript.Call{Name: name}); res.Err == nil {
						return nil, nil
					}
				}
				return func(ctx context.Context) (string, string, error) {
					<-ctx.Done()
					return "", "", ctx.Err()
				}, nil
			}),
		))
		mustRegister(t, h, "peek", testscript.Command(
			testscript.CmdUsage{
				Summary: "read the referenced resource",
				Args:    "*ref",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				op, err := inv.ResolveRef(inv.Raw[0])
				if err != nil {
					return nil, err
				}
				v, ok := op.Resource()
				if !ok {
					h.appendLog("unpublished")
					return nil, nil
				}
				h.appendLog("serves " + v.(*res).name)
				return nil, nil
			}},
		))
		return h
	}

	// The fallback task's operation serves no value: the failed producer's
	// publication was rolled back with the reservation.
	h := newH(t)
	h.run(t, "chain producer &op\npeek *op\nprobe op\n")
	if want := []string{"unpublished", "running op"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}

	// A retrying publisher publishes anew: the started operation serves the
	// fresh value, not the dead producer's.
	h = newH(t)
	h.run(t, "chain producer freshproducer &op\npeek *op\nprobe op\n")
	if want := []string{"serves fresh", "running op"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}

	// What the delegating handler published before forwarding is its own:
	// the failed attempt does not strip it, and the fallback task serves it.
	h = newH(t)
	mustRegister(t, h, "chainpub", testscript.Command(
		testscript.CmdUsage{
			Summary: "publish, then forward to each named command in turn",
			Args:    "<command>...",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Publish(&res{name: "chainval"}); err != nil {
				return nil, err
			}
			for _, name := range inv.Args {
				if res := inv.Forward(testscript.Call{Name: name}); res.Err == nil {
					return nil, nil
				}
			}
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	h.run(t, "chainpub producer &op\npeek *op\nprobe op\n")
	if want := []string{"serves chainval", "running op"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestDiscardedForwardCancelsPreAttemptContext pins the context fix for a
// reservation the lineage discarded during a delegated forward: the refined
// context was canceled by the watcher, and the pre-attempt reservation
// context — captured here by the delegating handler before it forwarded —
// must be canceled by the failed attempt's restore, not left as a context
// that can never be canceled again.
func TestDiscardedForwardCancelsPreAttemptContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newOperationHarnessContext(t, ctx)
	var preDone <-chan struct{}
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "chain", testscript.Command(
		testscript.CmdUsage{Summary: "forward under a long deadline"},
		testscript.Handlers{Background: func(inv *testscript.Invocation) (testscript.Task, error) {
			// Before Run, the invocation context is the reservation
			// context: the same value a task would receive.
			preDone = inv.Context().Done()
			return nil, inv.Forward(testscript.Call{
				Name: "victim",
				Derive: func(p context.Context) (context.Context, context.CancelFunc) {
					return context.WithTimeout(p, time.Hour)
				},
			}).Err
		}}))
	mustRegister(t, h, "victim", testscript.Command(
		testscript.CmdUsage{Summary: "cancel the state context, discarding the reservation"},
		testscript.Handlers{Background: func(inv *testscript.Invocation) (testscript.Task, error) {
			op, ok := inv.Operation(inv.OperationName)
			if !ok {
				return nil, errors.New("reservation missing")
			}
			cancel()
			<-op.Done()
			return nil, errors.New("the attempt failed after the discard")
		}}))

	err := h.runErr(t, "chain &op\n")
	if !strings.Contains(err.Error(), "the attempt failed after the discard") {
		t.Fatalf("error = %v; want the failed attempt reported", err)
	}
	select {
	case <-preDone:
	case <-time.After(2 * time.Second):
		t.Error("the pre-attempt reservation context was not canceled")
	}
}
