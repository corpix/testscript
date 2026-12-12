// Tests for operation-scoped cleanup: OnCleanup registration, the
// engine-joined run at every terminal path, ordering, and rejections. The
// joins are deterministic — registered cleanups run synchronously before the
// operation is observed as complete, so a later statement always sees them.

package testscript_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"git.tatikoma.dev/corpix/testscript"
)

// cleanupCmd fails the statement until the given cleanup has run: a
// deterministic observation from a later statement.
func cleanupCmd(ch chan struct{}) testscript.Cmd {
	return testscript.Command(
		testscript.CmdUsage{Summary: "fail until the operation's cleanup has run"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			select {
			case <-ch:
				return nil
			default:
				return errors.New("the cleanup has not run")
			}
		})})
}

// TestOnCleanupJoinedAtCompletion pins that a registered cleanup runs before
// the operation is observed as complete: wait returns only after the
// cleanup, and the context cancellation that initiates it happened after the
// task returned.
func TestOnCleanupJoinedAtCompletion(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	cleaned := make(chan struct{})
	mustRegister(t, h, "openres", testscript.Command(
		testscript.CmdUsage{Summary: "register a cleanup and wait to be canceled"},
		testscript.Handlers{Background: func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.OnCleanup(func(context.Context) error {
				h.appendLog("cleanup ran")
				close(cleaned)
				return nil
			}); err != nil {
				return nil, err
			}
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}}))

	mustRegister(t, h, "closed", cleanupCmd(cleaned))
	h.run(t, "openres &s\ncancel *s\nwait *s\nclosed\n")
	if want := []string{"cleanup ran"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestOnCleanupErrorAtCompletion pins that a cleanup returning an error is
// recorded like a panicking one: engine-classified, so no expectation
// absorbs it. The cleanup's own error is operation-classified on purpose —
// absorbable by itself — so only the engine's classification of the
// recorded failure keeps the `?`-prefixed collection failing.
func TestOnCleanupErrorAtCompletion(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "openres", testscript.Command(
		testscript.CmdUsage{Summary: "register a failing cleanup, then complete"},
		testscript.Handlers{Background: func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.OnCleanup(func(context.Context) error {
				return testscript.OperationFailed(errors.New("close failed"))
			}); err != nil {
				return nil, err
			}
			return func(ctx context.Context) (string, string, error) {
				return "", "", nil
			}, nil
		}}))
	mustRegister(t, h, "collect", testscript.Command(
		testscript.CmdUsage{Summary: "collect the named operation directly", Args: "name"},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			op, ok := inv.Operation(inv.Args[0])
			if !ok {
				return nil, testscript.ErrUsage
			}
			res, collectErr := op.Collect(context.Background())
			if collectErr != nil {
				return nil, collectErr
			}
			return nil, res.Err
		}}))

	err := h.runErr(t, "? openres &s\n? collect s\n")
	if !strings.Contains(err.Error(), "cleanup: close failed") {
		t.Fatalf("error = %v; want the cleanup error reported", err)
	}
}

// TestOnCleanupJoinedAtRejectedInitiation pins that a failed initiation runs
// the registered cleanup synchronously before the statement error returns:
// the very next statement observes the resource released.
func TestOnCleanupJoinedAtRejectedInitiation(t *testing.T) {
	h := newOperationHarness(t)
	cleaned := make(chan struct{})
	mustRegister(t, h, "openres", testscript.Command(
		testscript.CmdUsage{Summary: "register a cleanup, publish, then fail initiation"},
		testscript.Handlers{Background: testscript.Inline(func(inv *testscript.Invocation) error {
			if err := inv.OnCleanup(func(context.Context) error {
				close(cleaned)
				return nil
			}); err != nil {
				return err
			}
			if err := inv.Publish("x"); err != nil {
				return err
			}
			return testscript.OperationFailed(errors.New("open failed"))
		})}))
	mustRegister(t, h, "closed", cleanupCmd(cleaned))

	// The tolerable failure lets the script succeed; the cleanup already
	// ran, synchronously inside the failed initiation's release.
	h.run(t, "? openres &lost\nclosed\n")
	select {
	case <-cleaned:
	default:
		t.Error("the rejected initiation's cleanup has not run")
	}
}

// TestOnCleanupJoinedAtFailedForward pins the continuation-path join: the
// failed attempt's registered cleanup runs synchronously during the restore —
// before the delegating handler's fallback task starts — while the delegating
// handler's own registration is kept for the operation's completion.
func TestOnCleanupJoinedAtFailedForward(t *testing.T) {
	h := newOperationHarness(t)
	var log []string
	handler := func(name string, fail bool) testscript.Handler {
		return func(inv *testscript.Invocation) (testscript.Task, error) {
			log = append(log, "start "+name)
			if err := inv.OnCleanup(func(context.Context) error {
				log = append(log, "cleanup "+name)
				return nil
			}); err != nil {
				return nil, err
			}
			if fail {
				return nil, testscript.OperationFailed(errors.New(name + " failed"))
			}
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", nil
			}, nil
		}
	}
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "producer", testscript.Command(
		testscript.CmdUsage{Summary: "publish, then fail"},
		testscript.Handlers{Background: handler("producer", true)}))
	mustRegister(t, h, "secondary", testscript.Command(
		testscript.CmdUsage{Summary: "publish and run to completion"},
		testscript.Handlers{Background: handler("secondary", false)}))
	mustRegister(t, h, "chain", testscript.Command(
		testscript.CmdUsage{Summary: "forward, then fall back to the second", Args: "<first> <second>"},
		testscript.Handlers{Background: func(inv *testscript.Invocation) (testscript.Task, error) {
			if res := inv.Forward(testscript.Call{Name: inv.Args[0]}); res.Err == nil {
				return nil, nil
			}
			return nil, inv.Forward(testscript.Call{Name: inv.Args[1]}).Err
		}}))

	h.run(t, "chain producer secondary &op\nprobe op\ncancel *op\nwait *op\n")

	// The failed producer's cleanup ran during the restore, before the
	// fallback task started; the kept cleanup ran at the operation's
	// completion, after it was canceled.
	want := []string{"start producer", "cleanup producer", "start secondary", "cleanup secondary"}
	if strings.Join(log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", log, want)
	}
}

// TestOnCleanupOrderAndPanic pins the run order and the recovery: cleanups
// run in reverse registration order, a panicking cleanup is recovered and
// recorded — surfacing at wait — and the remaining cleanups still run.
func TestOnCleanupOrderAndPanic(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	cleaned := make(chan struct{})
	mustRegister(t, h, "openres", testscript.Command(
		testscript.CmdUsage{Summary: "register a panicking and a real cleanup"},
		testscript.Handlers{Background: func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.OnCleanup(func(context.Context) error {
				h.appendLog("first")
				return nil
			}); err != nil {
				return nil, err
			}
			if err := inv.OnCleanup(func(context.Context) error {
				close(cleaned)
				panic("cleanup explosion")
			}); err != nil {
				return nil, err
			}
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}}))

	mustRegister(t, h, "closed", cleanupCmd(cleaned))
	// The panicking cleanup's failure surfaces at wait, joined into the
	// operation's outcome: engine-classified, so no expectation absorbs it.
	err := h.runErr(t, "openres &s\ncancel *s\n? wait *s\n")
	if !strings.Contains(err.Error(), "cleanup panicked") {
		t.Fatalf("error = %v; want the panicking cleanup reported", err)
	}
	if want := []string{"first"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q: the real cleanup ran after the panicking one", h.log, want)
	}
	if !closedBefore(cleaned, err) {
		t.Error("the cleanup completed after the failure was reported")
	}
}

// closedBefore reports whether ch was closed before err came back from a
// failed script: the cleanup completed before the failure was reported.
func closedBefore(ch chan struct{}, err error) bool {
	if err == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// TestOnCleanupDiscard pins that a reservation discarded by lineage
// cancellation runs its registered cleanup synchronously before the
// operation is observed as discarded: the statement that triggered the
// discard can wait on the operation and find the cleanup done. The cleanup
// calls back into its operation, pinning the watcher's lock discipline —
// the cleanups run with op.mu released.
func TestOnCleanupDiscard(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newOperationHarnessContext(t, ctx)
	cleaned := make(chan struct{})
	mustRegister(t, h, "victim", testscript.Command(
		testscript.CmdUsage{Summary: "cancel the state context, discarding the reservation"},
		testscript.Handlers{Background: testscript.Inline(func(inv *testscript.Invocation) error {
			op, ok := inv.Operation(inv.OperationName)
			if !ok {
				return errors.New("reservation missing")
			}
			if err := inv.OnCleanup(func(context.Context) error {
				_ = op.Context()
				_ = op.Canceled()
				_, _ = op.Resource()
				close(cleaned)
				return nil
			}); err != nil {
				return err
			}
			cancel()
			<-op.Done()
			return testscript.OperationFailed(errors.New("discarded"))
		})}))

	// The state context stays canceled: the script's error is expected, and
	// the registered cleanup ran inside the watcher, before the operation
	// was observed as discarded.
	_ = h.runErr(t, "? victim &op\n")
	select {
	case <-cleaned:
	default:
		t.Error("the discarded reservation's cleanup has not run")
	}
}

// TestOnCleanupRejections pins the guards: a foreground invocation has no
// reservation, and a nil function is rejected.
func TestOnCleanupRejections(t *testing.T) {
	newH := func(t *testing.T) *harness {
		h := newOperationHarness(t)
		mustRegister(t, h, "attach", testscript.Command(
			testscript.CmdUsage{Summary: "register an operation cleanup in the foreground"},
			testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
				return inv.OnCleanup(func(context.Context) error { return nil })
			})}))
		mustRegister(t, h, "attachnil", testscript.Command(
			testscript.CmdUsage{Summary: "register a nil cleanup"},
			testscript.Handlers{Background: testscript.Inline(func(inv *testscript.Invocation) error {
				return inv.OnCleanup(nil)
			})}))
		return h
	}

	err := newH(t).runErr(t, "attach\n")
	if !strings.Contains(err.Error(), "no background reservation to clean up") {
		t.Fatalf("error = %v; want the foreground registration rejected", err)
	}

	err = newH(t).runErr(t, "attachnil &x\n")
	if !strings.Contains(err.Error(), "OnCleanup: nil cleanup") {
		t.Fatalf("error = %v; want the nil cleanup rejected", err)
	}
}

// TestOnCleanupFailureAtReservedCancel pins that a cleanup failure during a
// reserved-cancel discard is terminal: the statement fails even though the
// handler's own error is classified, and the failure names the panic.
func TestOnCleanupFailureAtReservedCancel(t *testing.T) {
	h := newOperationHarness(t)
	cleaned := make(chan struct{})
	mustRegister(t, h, "selfcancel", testscript.Command(
		testscript.CmdUsage{Summary: "register a panicking cleanup, then cancel the reservation"},
		testscript.Handlers{Background: testscript.Inline(func(inv *testscript.Invocation) error {
			if err := inv.OnCleanup(func(context.Context) error {
				close(cleaned)
				panic("reserved cancel boom")
			}); err != nil {
				return err
			}
			if op, ok := inv.Operation(inv.OperationName); ok {
				op.Cancel()
			}
			return testscript.OperationFailed(errors.New("selfcancel failed"))
		})}))

	err := h.runErr(t, "? selfcancel &x\n")
	if !strings.Contains(err.Error(), "reserved cancel boom") {
		t.Fatalf("error = %v; want the cleanup panic reported", err)
	}
	select {
	case <-cleaned:
	default:
		t.Error("the cleanup has not run")
	}
}

// TestOnCleanupDeadlockFreeAtReservedCancel pins that a cleanup may call
// back into its operation when a reserved reservation is canceled: Cancel
// releases op.mu before running the registered cleanups, so the callbacks —
// Context, Canceled, Resource, and a re-entrant Cancel — complete instead of
// deadlocking on the lock the cancel holds. With the lock held across the
// callbacks this test hangs until the suite timeout fails it.
func TestOnCleanupDeadlockFreeAtReservedCancel(t *testing.T) {
	h := newOperationHarness(t)
	cleaned := make(chan struct{})
	mustRegister(t, h, "openres", testscript.Command(
		testscript.CmdUsage{Summary: "register a cleanup that inspects the operation, then cancel the reservation"},
		testscript.Handlers{Background: testscript.Inline(func(inv *testscript.Invocation) error {
			op, ok := inv.Operation(inv.OperationName)
			if !ok {
				return errors.New("reservation missing")
			}
			if err := inv.OnCleanup(func(context.Context) error {
				_ = op.Context()
				_ = op.Canceled()
				_, _ = op.Resource()
				op.Cancel()
				h.appendLog("inspected")
				close(cleaned)
				return nil
			}); err != nil {
				return err
			}
			op.Cancel()
			return testscript.OperationFailed(errors.New("openres canceled"))
		})}))

	mustRegister(t, h, "closed", cleanupCmd(cleaned))
	h.run(t, "? openres &s\nclosed\n")
	if want := []string{"inspected"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestOnCleanupDiscardFailureJoinedAtRelease pins that the statement's own
// release waits for a lineage watcher that is still running the discarded
// reservation's cleanups: the watcher settles the discard under the lock but
// records its cleanups' failure and closes the completion channel
// afterwards, and the release must not read the recorded failure — or finish
// the statement — before that. Without the wait the failure is dropped and
// the `?` statement silently passes.
func TestOnCleanupDiscardFailureJoinedAtRelease(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newOperationHarnessContext(t, ctx)
	entered := make(chan struct{})
	releaseCleaned := make(chan struct{})
	mustRegister(t, h, "victim", testscript.Command(
		testscript.CmdUsage{Summary: "cancel the state context, discarding the reservation"},
		testscript.Handlers{Background: testscript.Inline(func(inv *testscript.Invocation) error {
			if err := inv.OnCleanup(func(context.Context) error {
				// The watcher runs this after settling the discard: the
				// statement's release races these cleanups' completion.
				close(entered)
				<-releaseCleaned
				panic("release race boom")
			}); err != nil {
				return err
			}
			cancel()
			<-entered
			return testscript.OperationFailed(errors.New("discarded"))
		})}))

	errc := make(chan error, 1)
	go func() {
		var log bytes.Buffer
		errc <- h.engine.Execute(h.state, "testscript.txt",
			bufio.NewReader(strings.NewReader("? victim &op\n")), &log)
	}()
	<-entered
	// The cleanup is running, its panic not yet recorded. The statement's
	// release must wait for the watcher to finish: the script cannot
	// complete while the cleanup is held.
	select {
	case err := <-errc:
		close(releaseCleaned)
		t.Fatalf("script error = %v; want the release to wait for the watcher's cleanups", err)
	case <-time.After(5 * time.Second):
		// The release is waiting. Let the cleanups finish: the watcher
		// records and joins the panic, closes the completion channel, and
		// the release surfaces the failure in the script's error.
		close(releaseCleaned)
	}
	err := <-errc
	if err == nil || !strings.Contains(err.Error(), "release race boom") {
		t.Fatalf("error = %v; want the watcher-recorded cleanup panic reported", err)
	}
	if err := h.state.CloseAndWait(io.Discard); err != nil {
		t.Errorf("close: %v", err)
	}
}

// TestOnCleanupDeadlockFree pins that a cleanup may call back into its
// operation (Context, Canceled, Resource, Cancel): the engine releases
// op.mu before running registered cleanups, so a cleanup that inspects its
// operation cannot deadlock the completion path. With the lock held across
// the callbacks this test hangs until the suite timeout fails it.
func TestOnCleanupDeadlockFree(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	cleaned := make(chan struct{})
	mustRegister(t, h, "openres", testscript.Command(
		testscript.CmdUsage{Summary: "register a cleanup that inspects the operation"},
		testscript.Handlers{Background: func(inv *testscript.Invocation) (testscript.Task, error) {
			op, ok := inv.Operation(inv.OperationName)
			if !ok {
				return nil, errors.New("reservation missing")
			}
			if err := inv.OnCleanup(func(context.Context) error {
				_ = op.Context()
				_ = op.Canceled()
				_, _ = op.Resource()
				h.appendLog("inspected")
				close(cleaned)
				return nil
			}); err != nil {
				return nil, err
			}
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}}))

	mustRegister(t, h, "closed", cleanupCmd(cleaned))
	h.run(t, "openres &s\ncancel *s\nwait *s\nclosed\n")
	if want := []string{"inspected"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}
