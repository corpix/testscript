// Execution-mode tests: the contracts established by the unified invocation
// pipeline — Invoke, Start, and Forward as orthogonal entry points, scope
// selection, and the relationship between independent execution and a
// statement's background intent.

package testscript_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"git.tatikoma.dev/corpix/testscript"
)

// TestCrossStateScopeRejected pins the scope-selection validity rule: a scope
// handle governs only executions of its own script state. A handler cannot
// dispatch an invocation of one state under a scope created by another.
func TestCrossStateScopeRejected(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)

	// A second script state retains one of its scopes.
	other := newHarness(t, context.Background(), nil, nil)
	var foreign *testscript.Scope
	mustRegister(t, other, "keep", testscript.Command(
		testscript.CmdUsage{Summary: "retain the scope"},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				foreign = s
				return nil
			})
		}))
	other.run(t, "keep\n")

	mustRegister(t, h, "usurp", testscript.Command(
		testscript.CmdUsage{Summary: "execute under a foreign scope"},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(testscript.Call{Scope: foreign, Name: "note", Args: []testscript.Arg{testscript.Literal("hi")}})
			if res.Err == nil {
				return nil, errors.New("want the foreign scope rejected")
			}
			h.appendLog("rejected: " + res.Err.Error())
			return nil, nil
		}))

	h.run(t, "usurp\n")
	if len(h.log) != 1 || !strings.Contains(h.log[0], "scope belongs to a different execution state") {
		t.Errorf("log = %q; want the cross-state selection rejected", h.log)
	}
}

// TestProgrammaticStartTargetsDelegationOnlyCommand pins that Start accepts
// the same background-capable commands as script statements: a command whose
// usage declares only Delegates satisfies the fresh reservation through its
// own forward, without returning a task.
func TestProgrammaticStartTargetsDelegationOnlyCommand(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "wrap", testscript.Command(
		testscript.CmdUsage{Summary: "hand the execution to the named command", Args: "<command> [arg...]", Delegates: true},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Forward(testscript.Call{Name: inv.Args[0], Args: inv.Raw[1:]}).Err
		}))

	mustRegister(t, h, "launcher", testscript.Command(
		testscript.CmdUsage{Summary: "start a wrap-wrapped worker in the background"},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Start(testscript.Call{
				Name: "wrap",
				Args: []testscript.Arg{testscript.Literal("worker")},
			}, "bgw").Err
		}))

	h.run(t, "launcher\nprobe bgw\ncancel bgw\nwait bgw\nprobe bgw\n")
	want := []string{"start bgw", "running bgw", "cause canceled by request", "unknown bgw"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

// TestScriptAndProgrammaticInitiationAgree pins that a background operation
// started by a script statement and one started programmatically through
// Start behave identically: same identity claim, same cause reporting, and
// the same collection.
func TestScriptAndProgrammaticInitiationAgree(t *testing.T) {
	newH := func(t *testing.T) *harness {
		h := newOperationHarness(t)
		mustRegister(t, h, "wait", testscript.Wait())
		mustRegister(t, h, "spawner", testscript.Command(
			testscript.CmdUsage{Summary: "start a named worker programmatically"},
			func(inv *testscript.Invocation) (testscript.Task, error) {
				return nil, inv.Start(testscript.Call{Name: "worker"}, "shared").Err
			}))
		return h
	}

	scriptH := newH(t)
	scriptH.run(t, "worker &shared\ncancel shared\nwait shared\nprobe shared\n")

	programH := newH(t)
	programH.run(t, "spawner\ncancel shared\nwait shared\nprobe shared\n")

	want := []string{"start shared", "cause canceled by request", "unknown shared"}
	if got := strings.Join(scriptH.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("script log = %q; want %q", got, strings.Join(want, "|"))
	}
	if got := strings.Join(programH.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("programmatic log = %q; want %q", got, strings.Join(want, "|"))
	}
}

// TestForegroundForwardEvaluatesExpectationOnce pins the foreground
// delegation contract: the statement's expectation is evaluated once, at the
// statement — a classified failure propagates through the forward to the
// handler and satisfies the statement's own negation, and the nested
// execution neither absorbs nor re-evaluates it.
func TestForegroundForwardEvaluatesExpectationOnce(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "failer", testscript.Command(
		testscript.CmdUsage{Summary: "fail with a classified operation failure"},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, testscript.OperationFailed(errors.New("forwarded boom"))
		}))
	mustRegister(t, h, "fwd", testscript.Command(
		testscript.CmdUsage{Summary: "delegate to the named command", Args: "<command>", Delegates: true},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Forward(testscript.Call{Name: inv.Args[0]}).Err
		}))

	// The negated statement tolerates the classified failure once, and the
	// script continues.
	h.run(t, "! fwd failer\nnote reached\n")
	if !slicesContainsPrefix(h.log, "reached") {
		t.Errorf("log = %q; want the script to continue after the negated forward", h.log)
	}

	// Without the negation the forwarded failure propagates, framed once.
	err := h.runErr(t, "fwd failer\n")
	if err == nil || !strings.Contains(err.Error(), "forwarded boom") {
		t.Fatalf("execute error = %v; want the forwarded failure propagated", err)
	}
	if n := strings.Count(err.Error(), "forwarded boom"); n != 1 {
		t.Errorf("error reports the failure %d times; want exactly once: %v", n, err)
	}
}

// TestPreparationDuringPendingReservation pins the orthogonality contract: an
// outstanding background intent does not restrict independent synchronous
// execution. A background statement's handler runs preparation commands with
// Invoke, then satisfies the intent with one Forward.
func TestPreparationDuringPendingReservation(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "prepare", testscript.Command(
		testscript.CmdUsage{Summary: "record the preparation"},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog("prepared")
			return nil, nil
		}))
	mustRegister(t, h, "connect", testscript.Command(
		testscript.CmdUsage{Summary: "prepare, then delegate", Delegates: true},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Invoke(testscript.Call{Name: "prepare"}).Err; err != nil {
				return nil, err
			}
			return nil, inv.Forward(testscript.Call{Name: "worker"}).Err
		}))

	h.run(t, "connect &conn\nprobe conn\ncancel conn\nwait conn\nprobe conn\n")
	want := []string{"prepared", "start conn", "running conn", "cause canceled by request", "unknown conn"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

// TestForwardIntoAnotherScope pins the ownership split across a scope
// selection: visibility follows the selected scope, while the forwarded
// reservation keeps its original owner — the operation survives the selected
// scope's disposal and its statement, and is reported at the teardown.
func TestForwardIntoAnotherScope(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "shortlived", testscript.Command(
		testscript.CmdUsage{Summary: "open a scope and delegate through it", Delegates: true},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.InScope(func(s *testscript.Scope) error {
				return inv.Forward(testscript.Call{Scope: s, Name: "worker"}).Err
			}); err != nil {
				return nil, err
			}
			// The selected scope is disposed; the forwarded operation is
			// not owned by it and stays running.
			op, ok := inv.Operation(inv.OperationName)
			if !ok {
				return nil, errors.New("the forwarded reservation went missing")
			}
			select {
			case <-op.Done():
				return nil, errors.New("the selected scope's disposal canceled the forwarded operation")
			default:
			}
			h.appendLog("survived scope")
			return nil, nil
		}))

	h.run(t, "shortlived &op\nprobe op\ncancel op\nwait op\nprobe op\n")
	want := []string{"start op", "survived scope", "running op", "cause canceled by request", "unknown op"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}

	var log bytes.Buffer
	if err := h.state.CloseAndWait(&log); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestStartIntoSelectedScopeIsOwnedByIt is the contrast to the forwarding
// rule: an independent background initiation is owned by the selected scope,
// and the scope's disposal cancels and reports it.
func TestStartIntoSelectedScopeIsOwnedByIt(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "spawnscoped", testscript.Command(
		testscript.CmdUsage{Summary: "start an operation owned by a fresh scope"},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				return inv.Start(testscript.Call{Scope: s, Name: "worker"}, "owned").Err
			})
		}))

	err := h.runErr(t, "spawnscoped\n")
	if !strings.Contains(err.Error(), `"owned"`) || !strings.Contains(err.Error(), "scope is closing") {
		t.Fatalf("error = %v; want the disposal-canceled operation reported", err)
	}
}

// TestScopeSelectionInheritsContext pins that context remains an invocation
// concern under a scope selection: the call's derivation governs the nested
// execution, the operation is owned by — and reported through — the selected
// scope, and its output reaches the caller without touching the state's
// buffers.
func TestScopeSelectionInheritsContext(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "deadline", testscript.Command(
		testscript.CmdUsage{Summary: "run until canceled", Async: true},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "deadline output\n", "", ctx.Err()
			}, nil
		}))
	mustRegister(t, h, "launchbounded", testscript.Command(
		testscript.CmdUsage{Summary: "start a worker in a scope, under a derivation"},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				res := inv.Start(testscript.Call{
					Scope: s,
					Name:  "deadline",
					Derive: func(p context.Context) (context.Context, context.CancelFunc) {
						return context.WithTimeout(p, 50*time.Millisecond)
					},
				}, "dl")
				if res.Err != nil {
					return res.Err
				}
				op, ok := s.Operation("dl")
				if !ok {
					return errors.New("operation dl missing from the selected scope")
				}
				opRes, resErr := op.Collect(context.Background())
				if resErr != nil {
					return resErr
				}
				if opRes.Err == nil {
					return errors.New("want the deadline to interrupt the operation")
				}
				if opRes.Stdout != "deadline output\n" {
					return errors.New("the operation's output went missing")
				}
				h.appendLog("collected under derivation")
				return nil
			})
		}))

	h.run(t, "launchbounded\n")
	if len(h.log) != 1 || h.log[0] != "collected under derivation" {
		t.Errorf("log = %q; want the collected confirmation", h.log)
	}
	if h.state.Stdout() != "" {
		t.Errorf("stdout buffer = %q; want it untouched by the operation's output", h.state.Stdout())
	}
}

// TestInvokeBlockWithoutBlock pins the block helpers' presence validation:
// executing a command's own block without a block is an engine-classified
// error, not an obscure resolution failure.
func TestInvokeBlockWithoutBlock(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "blockless", testscript.Command(
		testscript.CmdUsage{Summary: "try to execute a block it does not have"},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.InvokeBlock()
			if res.Err == nil {
				return nil, errors.New("want the missing block rejected")
			}
			h.appendLog("rejected: " + res.Err.Error())
			return nil, nil
		}))
	mustRegister(t, h, "scopedless", testscript.Command(
		testscript.CmdUsage{Summary: "try to execute a scoped block it does not have"},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.InvokeScopedBlock(func(*testscript.Scope) error { return nil })
			if res.Err == nil {
				return nil, errors.New("want the missing block rejected")
			}
			h.appendLog("rejected: " + res.Err.Error())
			return nil, nil
		}))

	h.run(t, "blockless\nscopedless\n")
	if len(h.log) != 2 {
		t.Fatalf("log = %q; want both rejections", h.log)
	}
	for _, entry := range h.log {
		if !strings.Contains(entry, "command has no block") {
			t.Errorf("log = %q; want the missing-block rejection", h.log)
		}
	}
}

// TestInvokeScopedBlockSetupFailure pins the scoped-block lifecycle under a
// partial setup: a setup failure disposes the scope — cleanups run — and the
// block never executes, with the setup's classification preserved and any
// cleanup failure joined as a terminal outcome.
func TestInvokeScopedBlockSetupFailure(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "inside", testscript.Command(
		testscript.CmdUsage{Summary: "record a body execution"},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog("body ran")
			return nil, nil
		}))
	mustRegister(t, h, "withsetup", testscript.Command(
		testscript.CmdUsage{Summary: "acquire, then run the block", Block: "<action...>"},
		func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InvokeScopedBlock(func(s *testscript.Scope) error {
				if err := s.OnCleanup(func(context.Context) error {
					h.appendLog("cleanup")
					return nil
				}); err != nil {
					return err
				}
				return testscript.OperationFailed(errors.New("setup boom"))
			}).Err
		}))

	err := h.runErr(t, "withsetup do\ninside\nend\nnote unreachable\n")
	if !strings.Contains(err.Error(), "setup boom") {
		t.Fatalf("error = %v; want the setup failure classified", err)
	}
	want := []string{"cleanup"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want the disposal's cleanup and no body execution", got)
	}
}

// slicesContainsPrefix reports whether any entry starts with prefix.
func slicesContainsPrefix(entries []string, prefix string) bool {
	for _, e := range entries {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}
