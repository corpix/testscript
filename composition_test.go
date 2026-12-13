// Composition tests: block handlers implementing distinct execution
// semantics — scoped execution with resources, result supervision with
// retries — using the same public primitives. These demonstrate the
// architectural capabilities of blocks; they are not production commands.

package testscript_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"git.tatikoma.dev/corpix/testscript"
)

// TestCompositionScopedExecution pins the scoped-execution pattern: the
// handler introduces local bindings and resources, executes the body, and
// disposes its scope — the binding and the release are visible only inside.
func TestCompositionScopedExecution(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "with", testscript.Command(
		testscript.CmdUsage{
			Summary: "run the block with a resource bound",
			Args:    "name",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InvokeScopedBlock(func(s *testscript.Scope) error {
				if err := s.OnCleanup(func(context.Context) error {
					h.appendLog("release " + inv.Args[0])
					return nil
				}); err != nil {
					return err
				}
				return s.Bind("inspect", testscript.Command(
					testscript.CmdUsage{
						Summary: "inspect the resource",
					},
					testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
						h.appendLog("inspect:" + inv.Args[0])
						return nil, nil
					}},
				))
			}).Err
		}},
	))

	// The binding and the resource are scoped: a later inspect does not
	// resolve, and the surrounding statements ran.
	err := h.runErr(t, "note before\nwith resource do\ninspect resource\nend\nnote after\ninspect resource\n")
	if !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("error = %v; want the scoped binding gone afterwards", err)
	}
	want := []string{"before", "inspect:resource", "release resource", "after"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

// TestCompositionCleanupFailureFailsSupervision pins that a cleanup failure
// during block supervision fails the statement: it is engine-classified, so
// no expectation absorbs it.
func TestCompositionCleanupFailureFailsSupervision(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "with", testscript.Command(
		testscript.CmdUsage{
			Summary: "run the block with a failing cleanup",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				return s.OnCleanup(func(context.Context) error {
					return errors.New("release failed")
				})
			})
		}},
	))

	err := h.runErr(t, "with do\nnote inside\nend\n")
	if !strings.Contains(err.Error(), "cleanup: release failed") {
		t.Fatalf("error = %v; want the cleanup failure reported", err)
	}
}

// TestCompositionResultSupervision pins the result-supervision pattern: the
// handler retries operation-classified failures, propagates control outcomes
// and terminal failures untouched, and gives up after a bound. The retry
// policy lives entirely in the handler.
func TestCompositionResultSupervision(t *testing.T) {
	newH := func(t *testing.T) *harness {
		h := newHarness(t, context.Background(), nil, nil)
		attempts := 0
		mustRegister(t, h, "flaky", testscript.Command(
			testscript.CmdUsage{
				Summary: "fail on the first attempt",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				attempts++
				if attempts == 1 {
					return nil, testscript.OperationFailed(errors.New("flaky boom"))
				}
				return nil, nil
			}},
		))
		mustRegister(t, h, "always", testscript.Command(
			testscript.CmdUsage{
				Summary: "always fail with an operation failure",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				attempts++
				return nil, testscript.OperationFailed(errors.New("boom"))
			}},
		))
		mustRegister(t, h, "terminal", testscript.Command(
			testscript.CmdUsage{
				Summary: "always fail terminally",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				attempts++
				return nil, errors.New("terminal boom")
			}},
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
		mustRegister(t, h, "eventually", testscript.Command(
			testscript.CmdUsage{
				Summary: "retry the block until it succeeds",
				Args:    "bound",
				Block:   "<action...>",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				var bound int
				if _, err := fmt.Sscanf(inv.Args[0], "%d", &bound); err != nil {
					return nil, err
				}
				for attempt := 0; ; attempt++ {
					res := inv.InvokeBlock()
					if res.Err == nil {
						return nil, nil
					}
					// A control outcome or a terminal failure is not a
					// retryable result: propagate it untouched.
					if !errors.Is(res.Err, testscript.ErrOperation) && !errors.Is(res.Err, testscript.ErrAssertion) {
						return nil, res.Err
					}
					if attempt >= bound {
						return nil, res.Err
					}
					h.appendLog(fmt.Sprintf("retry %d", attempt))
				}
			}},
		))
		return h
	}

	// A classified failure is retried until the block succeeds.
	h := newH(t)
	h.run(t, "eventually 3 do\nflaky\nend\nnote reached\n")
	if !slices.Contains(h.log, "reached") || !slices.Contains(h.log, "retry 0") {
		t.Errorf("log = %q; want the retry and the eventual success", h.log)
	}

	// An exhausted bound returns the last classified failure.
	h = newH(t)
	err := h.runErr(t, "eventually 2 do\nalways\nend\n")
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %v; want the exhausted supervision to fail", err)
	}

	// A terminal failure is not retried: one attempt, immediate failure.
	h = newH(t)
	err = h.runErr(t, "eventually 3 do\nterminal\nend\n")
	if !strings.Contains(err.Error(), "terminal boom") {
		t.Fatalf("error = %v; want the terminal failure propagated", err)
	}

	// A control outcome is not retried: it propagates to the script
	// boundary, which ends execution cleanly.
	h = newH(t)
	out := h.run(t, "eventually 3 do\nstop\nend\nnote unreachable\n")
	if strings.Contains(out, "unreachable") {
		t.Errorf("transcript = %q; want the stop to end the script", out)
	}
}

// TestCompositionCleanupOnPanic pins that a body panic unwinds through the
// supervising scope — its cleanup still runs — and that the supervising
// handler observes the panic.
func TestCompositionCleanupOnPanic(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "paniccmd", testscript.Command(
		testscript.CmdUsage{
			Summary: "panic in the foreground",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			panic("body explosion")
		}},
	))
	mustRegister(t, h, "supervise", testscript.Command(
		testscript.CmdUsage{
			Summary: "run the block, observing panics",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				if err := s.OnCleanup(func(context.Context) error {
					h.appendLog("cleanup")
					return nil
				}); err != nil {
					return err
				}
				var bodyErr error
				func() {
					defer func() {
						if r := recover(); r != nil {
							bodyErr = fmt.Errorf("body panicked: %v", r)
						}
					}()
					bodyErr = inv.InvokeBlock().Err
				}()
				return bodyErr
			})
		}},
	))

	err := h.runErr(t, "supervise do\npaniccmd\nend\n")
	if !strings.Contains(err.Error(), "body panicked: body explosion") {
		t.Fatalf("error = %v; want the body panic reported", err)
	}
	if !slices.Contains(h.log, "cleanup") {
		t.Errorf("log = %q; want the cleanup to have run", h.log)
	}
}

// TestCompositionBackgroundOwnership pins the background-ownership pattern:
// operations started inside blocks are owned by the supervising scope, and
// a nested context modification composes with them.
func TestCompositionBackgroundOwnership(t *testing.T) {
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
	mustRegister(t, h, "verify", testscript.Command(
		testscript.CmdUsage{
			Summary: "record the argument",
			Args:    "what",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog("verify " + inv.Args[0])
			return nil, nil
		}},
	))
	mustRegister(t, h, "withscope", testscript.Command(
		testscript.CmdUsage{
			Summary: "run the block in a scope with a cleanup",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				if err := s.OnCleanup(func(context.Context) error {
					h.appendLog("cleanup")
					return nil
				}); err != nil {
					return err
				}
				return inv.Invoke(testscript.Call{Scope: s, Block: inv.Block()}).Err
			})
		}},
	))
	mustRegister(t, h, "bounded", testscript.Command(
		testscript.CmdUsage{
			Summary: "run the block under a deadline",
			Args:    "duration",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			d, err := time.ParseDuration(inv.Args[0])
			if err != nil {
				return nil, err
			}
			return nil, inv.Invoke(testscript.Call{
				Block: inv.Block(),
				Derive: func(p context.Context) (context.Context, context.CancelFunc) {
					return context.WithTimeout(p, d)
				},
			}).Err
		}},
	))

	h.run(t, "withscope do\n"+
		"worker &first\n"+
		"bounded 1s do\nverify one\nend\n"+
		"cancel *first\n"+
		"wait *first\n"+
		"end\n")
	want := []string{"verify one", "cleanup"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want the nested context inside the owned scope, cleanup last", got)
	}
}
