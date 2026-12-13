// Downstream readiness: representative test-harness scenarios built from
// the public extension surface, composed rather than tested in isolation.
// The commands are synthetic — network namespaces, RPC clients, and retry
// policies are stand-ins for what a downstream harness would implement —
// and all of them live outside the engine package.

package testscript_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"git.tatikoma.dev/corpix/testscript"
)

// TestDownstreamComposedScenario pins the illustrative composition: scoped
// resources, thread-pinned execution, nested context modifiers, retrying
// supervision, and background ownership — one script, one engine.
func TestDownstreamComposedScenario(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	register := func(name string, cmd testscript.Cmd) {
		if err := h.engine.Register(name, cmd); err != nil {
			t.Fatal(err)
		}
	}
	register("note", testscript.Command(
		testscript.CmdUsage{
			Summary: "record the argument",
			Args:    "what...",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog(strings.Join(inv.Args, " "))
			return nil, nil
		}},
	))
	register("with", testscript.Command(
		testscript.CmdUsage{
			Summary: "acquire a resource for the block",
			Args:    "name",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InvokeScopedBlock(func(s *testscript.Scope) error {
				if err := s.SetValue("resource", inv.Args[0]); err != nil {
					return err
				}
				return s.OnCleanup(func(context.Context) error {
					h.appendLog("release " + inv.Args[0])
					return nil
				})
			}).Err
		}},
	))
	register("use", testscript.Command(
		testscript.CmdUsage{
			Summary: "use the scoped resource",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			v, ok := inv.Value("resource")
			if !ok {
				return nil, errors.New("no resource in scope")
			}
			h.appendLog("use " + v.(string))
			return nil, nil
		}},
	))
	register("ns", testscript.Command(
		testscript.CmdUsage{
			Summary: "run the block pinned to one OS thread",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			// Namespace execution requires enter-and-stay: the handler
			// pins the goroutine to its OS thread, and synchronous block
			// execution stays on it for the whole body.
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			return nil, inv.InvokeBlock().Err
		}},
	))
	register("timeout", testscript.Command(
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
	requests := 0
	register("request", testscript.Command(
		testscript.CmdUsage{
			Summary: "perform a request that fails before warming up",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			requests++
			if requests == 1 {
				return nil, testscript.OperationFailed(errors.New("connection refused"))
			}
			return nil, nil
		}},
	))
	register("verify", testscript.Command(
		testscript.CmdUsage{
			Summary: "verify the response",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog("verified")
			return nil, nil
		}},
	))
	register("warm", testscript.Command(
		testscript.CmdUsage{
			Summary: "warm up the connection",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog("warm")
			return nil, nil
		}},
	))
	register("eventually", testscript.Command(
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
				// Retry only classified failures; control outcomes and
				// terminal failures propagate untouched.
				if !errors.Is(res.Err, testscript.ErrOperation) && !errors.Is(res.Err, testscript.ErrAssertion) {
					return nil, res.Err
				}
				if attempt >= bound {
					return nil, res.Err
				}
			}
		}},
	))
	register("worker", testscript.Command(
		testscript.CmdUsage{
			Summary: "run in the background until canceled",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			name := inv.OperationName
			return func(ctx context.Context) (string, string, error) {
				h.appendLog("worker " + name)
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	register("cancel", testscript.Cancel())
	register("wait", testscript.Wait())

	h.run(t, `
with resource do
    use
    ns do
        timeout 10s do
            warm
            eventually 3 do
                request
                verify
            end
        end
        worker &first
        cancel *first
        wait *first
    end
end
`)
	want := []string{
		"use resource",
		"warm",
		"verified",
		"worker first",
		"release resource",
	}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

// TestDownstreamAffinity pins the namespace-execution contract: the handler
// pins its goroutine to an OS thread, and synchronous block execution stays
// on that goroutine — so a namespace entered by the handler covers the
// body's commands. The body records execution while the pin is provably
// active (the handler releases the pin only after the body returned).
func TestDownstreamAffinity(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	inside := make(chan struct{})
	mustRegister(t, h, "pin", testscript.Command(
		testscript.CmdUsage{
			Summary: "pin the goroutine and run the block",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			// The pin is active for the whole body: signal after it returns.
			defer close(inside)
			return nil, inv.InvokeBlock().Err
		}},
	))
	mustRegister(t, h, "act", testscript.Command(
		testscript.CmdUsage{
			Summary: "run inside the pinned body",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog("inside-pin")
			return nil, nil
		}},
	))

	h.run(t, "pin do\nact\nend\n")
	select {
	case <-inside:
	default:
		t.Error("the body did not run inside the pinned handler")
	}
	if !slices.Contains(h.log, "inside-pin") {
		t.Errorf("log = %q; want the body command recorded", h.log)
	}
}

// TestDownstreamSession pins the long-lived-session pattern: a connection
// acquired by a scoped handler, used by body commands, and closed by the
// scope's cleanup — including when the body fails.
func TestDownstreamSession(t *testing.T) {
	newH := func(t *testing.T, program string) ([]string, error) {
		h := newHarness(t, context.Background(), nil, nil)
		mustRegister(t, h, "boom", failCmd(errors.New("body boom")))
		mustRegister(t, h, "connect", testscript.Command(
			testscript.CmdUsage{
				Summary: "open a session for the block",
				Block:   "<action...>",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				return nil, inv.InvokeScopedBlock(func(s *testscript.Scope) error {
					if err := s.SetValue("conn", "db1"); err != nil {
						return err
					}
					h.appendLog("open")
					return s.OnCleanup(func(context.Context) error {
						h.appendLog("close")
						return nil
					})
				}).Err
			}},
		))
		mustRegister(t, h, "query", testscript.Command(
			testscript.CmdUsage{
				Summary: "run a query on the session",
				Args:    "what",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				conn, ok := inv.Value("conn")
				if !ok {
					return nil, errors.New("no session")
				}
				h.appendLog("query " + inv.Args[0] + " on " + conn.(string))
				return nil, nil
			}},
		))

		err := h.engine.Execute(h.state, "testscript.txt", bufio.NewReader(strings.NewReader(program)), io.Discard)
		if err == nil {
			if cerr := h.state.CloseAndWait(io.Discard); cerr != nil {
				t.Errorf("close: %v", cerr)
			}
		}
		return h.log, err
	}

	t.Run("success", func(t *testing.T) {
		log, err := newH(t, "connect do\nquery users\nend\n")
		if err != nil {
			t.Fatalf("execute: %v", err)
		}
		want := []string{"open", "query users on db1", "close"}
		if got := strings.Join(log, "|"); got != strings.Join(want, "|") {
			t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
		}
	})

	t.Run("failure", func(t *testing.T) {
		log, err := newH(t, "connect do\nquery broken\nboom\nend\n")
		if err == nil || !strings.Contains(err.Error(), "body boom") {
			t.Fatalf("execute error = %v; want the body failure", err)
		}
		if !slices.Contains(log, "close") {
			t.Errorf("log = %q; want the resource released despite the failure", log)
		}
	})
}

// TestDownstreamOutputInspection pins the capture-and-transform pattern: a
// supervising handler captures the body's output — foreground and
// background — and asserts on it.
func TestDownstreamOutputInspection(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emitter", testscript.Command(
		testscript.CmdUsage{
			Summary: "emit output",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				return "users: 42\n", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "bgemitter", testscript.Command(
		testscript.CmdUsage{
			Summary: "emit output in the background",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(ctx context.Context) (string, string, error) {
				return "bg: done\n", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "capture", testscript.Command(
		testscript.CmdUsage{
			Summary: "capture and assert on the block's output",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(testscript.Call{Block: inv.Block(), CaptureOutput: true})
			if res.Err != nil {
				return nil, res.Err
			}
			if !strings.Contains(res.Stdout, "users: 42") {
				return nil, errors.New("output missing the count")
			}
			h.appendLog("asserted")
			return nil, nil
		}},
	))
	mustRegister(t, h, "capturebg", testscript.Command(
		testscript.CmdUsage{
			Summary: "capture a background emitter",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(testscript.Call{Block: inv.Block(), CaptureOutput: true})
			if res.Err != nil {
				return nil, res.Err
			}
			if !strings.Contains(res.Stdout, "bg: done\n") {
				return nil, errors.New("background output missing")
			}
			return nil, nil
		}},
	))

	h.run(t, "capture do\nemitter\nend\ncapturebg do\nbgemitter\nend\n")
	if !slices.Contains(h.log, "asserted") {
		t.Errorf("log = %q; want the capture asserted", h.log)
	}
}
