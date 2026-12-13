// Execution-mode tests: the contracts established by the unified invocation
// pipeline — Invoke, Start, and Forward as orthogonal entry points, scope
// selection, and the relationship between independent execution and a
// statement's background intent.

package testscript_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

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
		testscript.CmdUsage{
			Summary: "retain the scope",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				foreign = s
				return nil
			})
		}},
	))
	other.run(t, "keep\n")

	mustRegister(t, h, "usurp", testscript.Command(
		testscript.CmdUsage{
			Summary: "execute under a foreign scope",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(
				testscript.Call{Scope: foreign, Name: "note", Args: []testscript.Arg{testscript.Literal("hi")}},
			)
			if res.Err == nil {
				return nil, errors.New("want the foreign scope rejected")
			}
			h.appendLog("rejected: " + res.Err.Error())
			return nil, nil
		}},
	))

	h.run(t, "usurp\n")
	if len(h.log) != 1 || !strings.Contains(h.log[0], "scope belongs to a different execution state") {
		t.Errorf("log = %q; want the cross-state selection rejected", h.log)
	}
}

// TestProgrammaticStartTargetsDelegationOnlyCommand pins that Start accepts
// the same background-capable commands as script statements: a command whose
// usage declares only a Background handler satisfies the fresh reservation
// through its
// own forward, without returning a task.
func TestProgrammaticStartTargetsDelegationOnlyCommand(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "wrap", testscript.Command(
		testscript.CmdUsage{
			Summary: "hand the execution to the named command",
			Args:    "<command> [arg...]",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Forward(testscript.Call{Name: inv.Args[0], Args: inv.Raw[1:]}).Err
		}),
	))

	mustRegister(t, h, "launcher", testscript.Command(
		testscript.CmdUsage{
			Summary: "start a wrap-wrapped worker in the background",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Start(testscript.Call{
				Name: "wrap",
				Args: []testscript.Arg{testscript.Literal("worker")},
			}, "bgw").Err
		}},
	))

	h.run(t, "launcher\nprobe bgw\ncancel *bgw\nwait *bgw\nprobe bgw\n")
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
			testscript.CmdUsage{
				Summary: "start a named worker programmatically",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				return nil, inv.Start(testscript.Call{Name: "worker"}, "shared").Err
			}},
		))
		return h
	}

	scriptH := newH(t)
	scriptH.run(t, "worker &shared\ncancel *shared\nwait *shared\nprobe shared\n")

	programH := newH(t)
	programH.run(t, "spawner\ncancel *shared\nwait *shared\nprobe shared\n")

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
		testscript.CmdUsage{
			Summary: "fail with a classified operation failure",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, testscript.OperationFailed(errors.New("forwarded boom"))
		}},
	))
	mustRegister(t, h, "fwd", testscript.Command(
		testscript.CmdUsage{
			Summary: "delegate to the named command",
			Args:    "<command>",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Forward(testscript.Call{Name: inv.Args[0]}).Err
		}),
	))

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
		testscript.CmdUsage{
			Summary: "record the preparation",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog("prepared")
			return nil, nil
		}},
	))
	mustRegister(t, h, "connect", testscript.Command(
		testscript.CmdUsage{
			Summary: "prepare, then delegate",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Invoke(testscript.Call{Name: "prepare"}).Err; err != nil {
				return nil, err
			}
			return nil, inv.Forward(testscript.Call{Name: "worker"}).Err
		}),
	))

	h.run(t, "connect &conn\nprobe conn\ncancel *conn\nwait *conn\nprobe conn\n")
	want := []string{"prepared", "start conn", "running conn", "cause canceled by request", "unknown conn"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

// TestForwardIntoAnotherScope pins the ownership split across a scope
// selection: resolution follows the selected scope — the forwarded target
// resolves to a binding that exists only there — while the forwarded
// reservation keeps its original owner. After the selected scope's disposal
// the operation is still running, and left uncollected it is reported by the
// state's teardown.
func TestForwardIntoAnotherScope(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "shortlived", testscript.Command(
		testscript.CmdUsage{
			Summary: "open a scope and delegate through it",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			err := inv.InScope(func(s *testscript.Scope) error {
				// The target is bound only in the selected scope: if the
				// forward resolved anywhere else, it would fail as unknown.
				if err := s.Bind("scopedworker", testscript.Command(
					testscript.CmdUsage{
						Summary: "run in the selected scope",
					},
					testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
						return func(ctx context.Context) (string, string, error) {
							<-ctx.Done()
							return "", "", ctx.Err()
						}, nil
					}),
				)); err != nil {
					return err
				}
				return inv.Forward(testscript.Call{Scope: s, Name: "scopedworker"}).Err
			})
			if err != nil {
				return nil, err
			}
			// The selected scope is disposed now; the forwarded operation is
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
		}),
	))

	h.run(t, "shortlived &op\nprobe op\n")
	want := []string{"survived scope", "running op"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}

	// The operation was never collected: the teardown cancels and reports
	// it under the reserved name.
	var log bytes.Buffer
	if err := h.state.CloseAndWait(&log); err == nil || !strings.Contains(err.Error(), `"op"`) {
		t.Fatalf("close = %v; want the forwarded operation reported", err)
	}
	if !strings.Contains(log.String(), "background op completed") {
		t.Errorf("teardown log = %q; want the operation's completion report", log.String())
	}
}

// TestStartIntoSelectedScopeIsOwnedByIt is the contrast to the forwarding
// rule: an independent background initiation is owned by the selected scope,
// and the scope's disposal cancels and reports it.
func TestStartIntoSelectedScopeIsOwnedByIt(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "spawnscoped", testscript.Command(
		testscript.CmdUsage{
			Summary: "start an operation owned by a fresh scope",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				return inv.Start(testscript.Call{Scope: s, Name: "worker"}, "owned").Err
			})
		}},
	))

	err := h.runErr(t, "spawnscoped\n")
	if !strings.Contains(err.Error(), `"owned"`) || !strings.Contains(err.Error(), "scope is closing") {
		t.Fatalf("error = %v; want the disposal-canceled operation reported", err)
	}
}

// scopeKey marks the context value carried by the scope's opening context in
// TestScopeSelectionInheritsContext.
type scopeKey struct{}

// TestScopeSelectionInheritsContext pins that context remains an invocation
// concern under a scope selection. The scope's opening context carries one
// value for the key; a dispatch that crosses into the scope carries a
// different value for the same key (or none): the target must observe the
// dispatching invocation's derived value, not the scope's opening context.
func TestScopeSelectionInheritsContext(t *testing.T) {
	newH := func(t *testing.T, intermediateValue string) (*harness, string) {
		h := newHarness(t, context.Background(), nil, nil)
		var selected *testscript.Scope
		mustRegister(t, h, "opener", testscript.Command(
			testscript.CmdUsage{
				Summary: "derive the scope's opening context and open the scope",
				Block:   "<action...>",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				return nil, inv.Invoke(testscript.Call{
					Name:  "scopedsetup",
					Block: inv.Block(),
					Derive: func(p context.Context) (context.Context, context.CancelFunc) {
						return context.WithValue(p, scopeKey{}, "scope"), func() {}
					},
				}).Err
			}},
		))
		mustRegister(t, h, "scopedsetup", testscript.Command(
			testscript.CmdUsage{
				Summary: "open the scope, bind the probe into it, run the body",
				Block:   "<action...>",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				return nil, inv.InScope(func(s *testscript.Scope) error {
					selected = s
					if err := s.Bind("probe", testscript.Command(
						testscript.CmdUsage{
							Summary: "report the invocation context",
						},
						testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
							h.appendLog("ctx=" + strconv.Quote(fmt.Sprint(inv.Context().Value(scopeKey{}))))
							return nil, nil
						}},
					)); err != nil {
						return err
					}
					// The body runs outside the selected scope: the
					// forwarder is the execution that crosses into it.
					return inv.Invoke(testscript.Call{Block: inv.Block()}).Err
				})
			}},
		))
		mustRegister(t, h, "dispatcher", testscript.Command(
			testscript.CmdUsage{
				Summary: "derive the invocation context, then run the forwarder",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				return nil, inv.Invoke(testscript.Call{
					Name: "forwarder",
					Derive: func(p context.Context) (context.Context, context.CancelFunc) {
						return context.WithValue(p, scopeKey{}, intermediateValue), func() {}
					},
				}).Err
			}},
		))
		mustRegister(t, h, "forwarder", testscript.Command(
			testscript.CmdUsage{
				Summary: "dispatch into the scope without a derivation",
			},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				return nil, inv.Forward(testscript.Call{Scope: selected, Name: "probe"}).Err
			}),
		))

		// The observed value is the dispatching invocation's derivation.
		return h, "ctx=" + strconv.Quote(intermediateValue)
	}

	// The dispatch crossing into the scope observes the invoking
	// invocation's derivation.
	h, want := newH(t, "invoker")
	h.run(t, "opener do\ndispatcher\nend\n")
	if len(h.log) != 1 || h.log[0] != want {
		t.Errorf("log = %q; want %q: the dispatch must run under the invoking invocation's context", h.log, want)
	}

	// With the dispatching derivation clearing the key, the target observes
	// no value: the scope's opening context is not consulted.
	h, want = newH(t, "")
	h.run(t, "opener do\ndispatcher\nend\n")
	if len(h.log) != 1 || h.log[0] != want {
		t.Errorf("log = %q; want %q: a scope selection adds no context of its own", h.log, want)
	}
}

// TestInvokeBlockWithoutBlock pins the block helpers' presence validation:
// executing a command's own block without a block is a usage error, not an
// obscure resolution failure.
func TestInvokeBlockWithoutBlock(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "blockless", testscript.Command(
		testscript.CmdUsage{
			Summary: "try to execute a block it does not have",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.InvokeBlock()
			if res.Err == nil {
				return nil, errors.New("want the missing block rejected")
			}
			if !errors.Is(res.Err, testscript.ErrUsage) {
				return nil, fmt.Errorf("res.Err = %v; want a usage error", res.Err)
			}
			h.appendLog("rejected: " + res.Err.Error())
			return nil, nil
		}},
	))
	mustRegister(t, h, "scopedless", testscript.Command(
		testscript.CmdUsage{
			Summary: "try to execute a scoped block it does not have",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.InvokeScopedBlock(func(*testscript.Scope) error { return nil })
			if res.Err == nil {
				return nil, errors.New("want the missing block rejected")
			}
			if !errors.Is(res.Err, testscript.ErrUsage) {
				return nil, fmt.Errorf("res.Err = %v; want a usage error", res.Err)
			}
			h.appendLog("rejected: " + res.Err.Error())
			return nil, nil
		}},
	))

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
// block never executes. The setup's own classification is preserved (a
// negated statement absorbs it, exactly like a command failure), while a
// cleanup failure joins it as an engine-classified terminal outcome no
// expectation absorbs.
func TestInvokeScopedBlockSetupFailure(t *testing.T) {
	newH := func(t *testing.T, cleanupErr error) *harness {
		h := newHarness(t, context.Background(), nil, nil)
		mustRegister(t, h, "inside", testscript.Command(
			testscript.CmdUsage{
				Summary: "record a body execution",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				h.appendLog("body ran")
				return nil, nil
			}},
		))
		mustRegister(t, h, "withsetup", testscript.Command(
			testscript.CmdUsage{
				Summary: "acquire, then run the block",
				Block:   "<action...>",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				return nil, inv.InvokeScopedBlock(func(s *testscript.Scope) error {
					if err := s.OnCleanup(func(context.Context) error {
						h.appendLog("cleanup")
						return cleanupErr
					}); err != nil {
						return err
					}
					return testscript.OperationFailed(errors.New("setup boom"))
				}).Err
			}},
		))
		return h
	}

	// The block never runs and the cleanup does.
	h := newH(t, nil)
	err := h.runErr(t, "withsetup do\ninside\nend\nnote unreachable\n")
	if !strings.Contains(err.Error(), "setup boom") {
		t.Fatalf("error = %v; want the setup failure classified", err)
	}
	if got, want := strings.Join(h.log, "|"), "cleanup"; got != want {
		t.Errorf("log = %q; want %q", got, want)
	}

	// The setup's classification is preserved: a negated statement absorbs
	// the operation failure exactly like a command's own.
	h = newH(t, nil)
	h.run(t, "! withsetup do\nend\nnote reached\n")
	if !slicesContainsPrefix(h.log, "reached") {
		t.Errorf("log = %q; want the negated scoped block to absorb its setup failure", h.log)
	}

	// A cleanup failure joins the outcome and is terminal: no expectation
	// absorbs it.
	h = newH(t, errors.New("release boom"))
	err = h.runErr(t, "! withsetup do\nend\n")
	if !strings.Contains(err.Error(), "setup boom") || !strings.Contains(err.Error(), "cleanup: release boom") {
		t.Fatalf("error = %v; want the setup failure and the cleanup failure joined", err)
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

// TestBothReturnIsInternal pins D1 in both modes: a handler returning a task
// and an error is an internal error whose underlying text is preserved — the
// task does not run, and no expectation absorbs the rejection.
func TestBothReturnIsInternal(t *testing.T) {
	newH := func(t *testing.T) *harness {
		h := newHarness(t, context.Background(), nil, nil)
		mustRegister(t, h, "bothret", testscript.Command(
			testscript.CmdUsage{Summary: "return a task and an error"},
			testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
				return func(ctx context.Context) (string, string, error) {
					t.Error("the rejected task ran")
					return "", "", nil
				}, testscript.OperationFailed(errors.New("both boom"))
			})))
		return h
	}

	// Foreground: internal, terminal, underlying text preserved.
	err := newH(t).runErr(t, "bothret\n")
	if !strings.Contains(err.Error(), "both a task and an error") || !strings.Contains(err.Error(), "both boom") {
		t.Fatalf("error = %v; want the both-return internal error", err)
	}

	// Background: internal even under a negation — no expectation absorbs it.
	err = newH(t).runErr(t, "! bothret &x\n")
	if !strings.Contains(err.Error(), "both a task and an error") || !strings.Contains(err.Error(), "both boom") {
		t.Fatalf("error = %v; want the background both-return rejected", err)
	}
}
