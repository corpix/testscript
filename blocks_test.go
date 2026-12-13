// Characterization tests for block commands: synthetic handlers outside the
// engine exercise the public extension surface — inspecting, forwarding,
// and executing blocks under derived contexts, explicit scopes, and
// captures — without any block-specific machinery in the engine.
//
// These tests pin the current behavior. When a correction lands, the
// corresponding expectation is updated in the same commit.

package testscript_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.tatikoma.dev/corpix/testscript"
)

// blockRecorder is a block-capable command: it records the invocation, then
// executes the block the given number of times.
type blockRecorder struct {
	h     *harness
	times int
}

func (b *blockRecorder) Handlers() testscript.Handlers {
	return testscript.Handlers{Foreground: b.Run, Background: b.Run}
}

func (b *blockRecorder) Usage() *testscript.CmdUsage {
	return &testscript.CmdUsage{
		Summary: "execute the block a fixed number of times",
		Args:    "[name]",
		Block:   "<action...>",
	}
}

func (b *blockRecorder) Run(inv *testscript.Invocation) (testscript.Task, error) {
	verdict := "absent"
	if blk := inv.Block(); blk != nil {
		verdict = fmt.Sprintf("empty=%v", blk.Empty())
	}
	b.h.appendLog(fmt.Sprintf("blocky %s %s", strings.Join(inv.Args, ","), verdict))
	for i := 0; i < b.times && inv.Block() != nil; i++ {
		if err := inv.InvokeBlock().Err; err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func TestBlockSuppliedAndEmpty(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "blocky", &blockRecorder{h: h, times: 1})

	// A supplied but empty block is distinct from an absent one.
	h.run(t, "blocky args do\nend\nblocky bare\n")
	want := []string{
		"blocky args empty=true",
		"blocky bare absent",
	}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

func TestBlockRunsZeroOneManyTimes(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "act", testscript.Command(
		testscript.CmdUsage{
			Summary: "record one execution",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog("act")
			return nil, nil
		}},
	))
	mustRegister(t, h, "zero", &blockRecorder{h: h, times: 0})
	mustRegister(t, h, "once", &blockRecorder{h: h, times: 1})
	mustRegister(t, h, "thrice", &blockRecorder{h: h, times: 3})

	transcript := h.run(t, "zero do\n    act\nend\nonce do\n    act\nend\nthrice do\n    act\nend\n")
	var indented int
	for line := range strings.SplitSeq(transcript, "\n") {
		if line == "  > act" {
			indented++
		}
	}
	if indented != 4 {
		t.Errorf("want four statements indented by dispatch depth:\n%s", transcript)
	}
	want := []string{
		"blocky  empty=false", // zero: the block is supplied but never executed
		"blocky  empty=false", "act",
		"blocky  empty=false", "act", "act", "act",
	}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

func TestBlockRejectsUnexpectedBlock(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)

	err := h.runErr(t, "note hi do\nnote there\nend\n")
	if !strings.Contains(err.Error(), "command does not accept a block") {
		t.Fatalf("error = %v; want the unexpected block rejected", err)
	}
}

func TestBlockDirectInvocationCannotBeBackground(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "blocky", &blockRecorder{h: h, times: 1})
	mustRegister(t, h, "bg", testscript.Command(
		testscript.CmdUsage{
			Summary: "invoke the block directly in the background",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			blk := inv.Block()
			if blk == nil {
				return nil, errors.New("want a block")
			}
			res := inv.Start(testscript.Call{Block: blk}, "")
			if res.Err == nil {
				return nil, errors.New("want the background block rejected")
			}
			h.appendLog("rejected")
			return nil, nil
		}},
	))

	// The same rejection when the execution is governed by a selected scope.
	mustRegister(t, h, "bgscoped", testscript.Command(
		testscript.CmdUsage{
			Summary: "invoke the block directly in the background through a scope",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				res := inv.Start(testscript.Call{Scope: s, Block: inv.Block()}, "")
				if res.Err == nil {
					return errors.New("want the background block rejected")
				}
				h.appendLog("rejected")
				return nil
			})
		}},
	))

	h.run(t, "bg do\nend\nbgscoped do\nend\n")
	if want := []string{"rejected", "rejected"}; !slices.Contains(h.log, want[0]) || !slices.Contains(h.log, want[1]) {
		t.Errorf("log = %q; want both rejections recorded", h.log)
	}
}

// TestBlockDelegatesToNamedCommand pins that a modifier forwards the block
// without interpreting it: the named command receives it and executes it.
func TestBlockDelegatesToNamedCommand(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "act", testscript.Command(
		testscript.CmdUsage{
			Summary: "record one execution",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog("act")
			return nil, nil
		}},
	))
	mustRegister(t, h, "forwarder", testscript.Command(
		testscript.CmdUsage{
			Summary: "invoke the named command",
			Args:    "<command> [arg...]",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.Invoke(testscript.Call{
				Name:  inv.Args[0],
				Args:  inv.Raw[1:],
				Block: inv.Block(),
			}).Err
		}},
	))
	mustRegister(t, h, "blocky", &blockRecorder{h: h, times: 1})

	h.run(t, "forwarder blocky arg do\nact\nend\nforwarder blocky bare\n")
	want := []string{"blocky arg empty=false", "act", "blocky bare absent"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

// TestBlockRepeatedDeferredExpansion pins the repeat pattern: each execution
// of the same parsed block resolves commands and expands arguments against
// what is current at that time, without state rollback.
func TestBlockRepeatedDeferredExpansion(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "increment", testscript.Command(
		testscript.CmdUsage{
			Summary: "increment a counter variable",
			Args:    "name",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			name := inv.Args[0]
			n := 0
			if v, ok := inv.State.LookupEnv(name); ok {
				if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
					return nil, err
				}
			}
			return nil, inv.State.Setenv(name, fmt.Sprint(n+1))
		}},
	))
	mustRegister(t, h, "note-counter", testscript.Command(
		testscript.CmdUsage{
			Summary: "note the expanded argument",
			Args:    "what",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog(inv.Args[0])
			return nil, nil
		}},
	))
	mustRegister(t, h, "repeat3", &blockRecorder{h: h, times: 3})

	h.run(t, "repeat3 do\nincrement COUNTER\nnote-counter counter=$COUNTER\nend\n")
	want := []string{"blocky  empty=false", "counter=1", "counter=2", "counter=3"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want the deferred expansion per iteration", got)
	}
}

// TestBlockDynamicResolution pins that each block execution observes the
// current effective bindings: a shadowing command bound between iterations
// changes what the same body resolves to.
func TestBlockDynamicResolution(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	for _, name := range []string{"v1", "v2"} {
		mustRegister(t, h, name, testscript.Command(
			testscript.CmdUsage{
				Summary: "record one execution of " + name,
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				h.appendLog(name)
				return nil, nil
			}},
		))
	}
	// The shadow candidates are captured directly: a scope's Lookup resolves
	// its own bindings and its parents', not the engine registry.
	v1 := testscript.Command(
		testscript.CmdUsage{
			Summary: "record one execution of v1",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog("v1")
			return nil, nil
		}},
	)
	v2 := testscript.Command(
		testscript.CmdUsage{
			Summary: "record one execution of v2",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.appendLog("v2")
			return nil, nil
		}},
	)
	mustRegister(t, h, "v1", v1)
	mustRegister(t, h, "v2", v2)
	mustRegister(t, h, "twiceShadow", testscript.Command(
		testscript.CmdUsage{
			Summary: "run the block twice, shadowing act between runs",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				// Each iteration runs the same body in a fresh nested scope
				// whose act binding points at a different command.
				for _, shadow := range []testscript.Cmd{v1, v2} {
					if err := inv.InScope(func(inner *testscript.Scope) error {
						if err := inner.Bind("act", shadow); err != nil {
							return err
						}
						return inv.Invoke(testscript.Call{Scope: inner, Block: inv.Block()}).Err
					}); err != nil {
						return err
					}
				}
				return nil
			})
		}},
	))

	h.run(t, "twiceShadow do\nact\nend\n")
	want := []string{"v1", "v2"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want the second execution to resolve the shadowed binding", got)
	}
}

// TestBlockNestedContexts pins the context-modification pattern: each block
// invocation derives its own context, cancellation of the inner one leaves
// the outer free, and the outer deadline still bounds it.
func TestBlockNestedContexts(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "hang", testscript.Command(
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
			res := inv.Invoke(testscript.Call{
				Block: inv.Block(),
				Derive: func(p context.Context) (context.Context, context.CancelFunc) {
					return context.WithTimeout(p, d)
				},
			})
			h.appendLog(fmt.Sprintf("bounded %v failed=%v", inv.Args[0], res.Err != nil))
			return nil, nil
		}},
	))

	h.run(t, "bounded 200ms do\nnote before\nbounded 50ms do\nhang\nend\nnote after\nend\n")
	want := []string{
		"before",
		"bounded 50ms failed=true",
		"after",
		"bounded 200ms failed=false",
	}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want the inner deadline to fail the inner block only", got)
	}
}

// TestBlockBackgroundOwnership pins that operations started inside blocks
// follow the established ownership, cancellation, and waiting semantics: the
// supervising scope owns them, and its cleanup runs after the wait collected
// the operation.
func TestBlockBackgroundOwnership(t *testing.T) {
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

	h.run(t, "withscope do\nworker &first\ncancel *first\nwait *first\nend\n")
	// The operation's collection cause goes to the state log; the harness
	// log pins the ordering of the handler's own records.
	want := []string{"cleanup"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want the cleanup after the collected operation", got)
	}
}

// TestBlockCaptureAndControl pins that a captured block invocation carries
// the body's output in its result, and that a stop inside a block reaches
// the supervising handler, which propagates it to end the script cleanly.
func TestBlockCaptureAndControl(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emitter", testscript.Command(
		testscript.CmdUsage{
			Summary: "emit output",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				return "emitted\n", "", nil
			}, nil
		}),
	))
	mustRegister(t, h, "capture", testscript.Command(
		testscript.CmdUsage{
			Summary: "capture the block's output",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			res := inv.Invoke(testscript.Call{Block: inv.Block(), CaptureOutput: true})
			h.appendLog("captured:" + res.Stdout)
			return nil, res.Err
		}},
	))
	mustRegister(t, h, "stoppy", testscript.Command(
		testscript.CmdUsage{
			Summary: "run the block and propagate its outcome",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InvokeBlock().Err
		}},
	))

	out := h.run(t, "capture do\nemitter\nend\nstoppy do\nstop\nnote unreachable\nend\nnote unreachable\n")
	if want := "captured:emitted\n"; !slices.Contains(h.log, want) {
		t.Errorf("log = %q; want the captured output", h.log)
	}
	// The stop propagated through the block and the supervisor: the script
	// ended cleanly at the stop, before the unreachable statements.
	if strings.Contains(out, "unreachable") {
		t.Errorf("transcript = %q; want execution to stop inside the block", out)
	}
}

// TestCaptureParityAcrossEntryPoints pins that capture finalization is
// uniform across execution boundaries: a block executed through a selected
// scope returns its captured output in the Result exactly like a direct
// invocation, the captures keep the output out of the state's buffers and
// transcript, and output after them routes to the state (a capture left open
// past its invocation would strand later output; its closure on panic paths
// is pinned by TestCaptureClosedOnPanic).
//
// This pins the contract the unified invocation pipeline established; before
// it, the scope-selected path dropped both finalization steps.
func TestCaptureParityAcrossEntryPoints(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emitter", testscript.Command(
		testscript.CmdUsage{
			Summary: "emit output",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			return func(context.Context) (string, string, error) {
				return "emitted\n", "", nil
			}, nil
		}),
	))
	var invRes, scopeRes testscript.Result
	mustRegister(t, h, "captureviainvoke", testscript.Command(
		testscript.CmdUsage{
			Summary: "capture the block through Invocation.Invoke",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			invRes = inv.Invoke(testscript.Call{Block: inv.Block(), CaptureOutput: true})
			return nil, invRes.Err
		}},
	))
	mustRegister(t, h, "captureviasscope", testscript.Command(
		testscript.CmdUsage{
			Summary: "capture the block through a selected scope",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				scopeRes = inv.Invoke(testscript.Call{Scope: s, Block: inv.Block(), CaptureOutput: true})
				return scopeRes.Err
			})
		}},
	))

	out := h.run(t, "captureviainvoke do\nemitter\nend\n"+
		"captureviasscope do\nemitter\nemitter &bg\nend\n")

	if invRes.Err != nil {
		t.Fatalf("Invocation.Invoke: %v", invRes.Err)
	}
	if want := "emitted\n"; invRes.Stdout != want {
		t.Errorf("Invocation.Invoke Stdout = %q; want %q", invRes.Stdout, want)
	}
	if scopeRes.Err != nil {
		t.Fatalf("scope-selected invoke: %v", scopeRes.Err)
	}
	if want := "emitted\n"; scopeRes.Stdout != want {
		t.Errorf("scope-selected invoke Stdout = %q; want %q", scopeRes.Stdout, want)
	}
	// The captured sections kept their output out of the state's buffers.
	if got := h.state.Stdout(); got != "" {
		t.Errorf("stdout buffer = %q; want it untouched by the captured output", got)
	}
	// The scope-selected block also started a background emitter whose
	// invocation retains the capture's sink. The capture was closed when
	// the invocation returned, so the disposal's collection routes the
	// operation's output to the transcript instead of swallowing it into
	// the dead sink: exactly one routed section, from the background
	// operation.
	if n := strings.Count(out, "[stdout]"); n != 1 {
		t.Errorf("transcript routes %d output sections; want exactly the background operation's:\n%s", n, out)
	}
	if !strings.Contains(out, "emitted\n") {
		t.Errorf("transcript = %q; want the background operation's captured-then-released output", out)
	}

	// After the captured invocations returned, an uncaptured emission
	// routes to the state again.
	h.run(t, "emitter\n")
	if want := "emitted\n"; h.state.Stdout() != want {
		t.Errorf("stdout buffer = %q; want the post-capture emission", h.state.Stdout())
	}
}

// TestConcurrentBlockExecutions pins that independent executions sharing one
// engine compose: block scripts on separate states run concurrently.
func TestConcurrentBlockExecutions(t *testing.T) {
	e := testscript.NewEngine()
	mustRegisterShared(t, e, "act", testscript.Command(
		testscript.CmdUsage{
			Summary: "succeed",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, nil
		}},
	))
	mustRegisterShared(t, e, "thrice", testscript.Command(
		testscript.CmdUsage{
			Summary: "execute the block three times",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			for range 3 {
				if err := inv.InvokeBlock().Err; err != nil {
					return nil, err
				}
			}
			return nil, nil
		}},
	))

	const runs = 4
	var wg sync.WaitGroup
	for range runs {
		wg.Go(func() {
			s, err := testscript.NewState(context.Background(), t.TempDir(), nil)
			if err != nil {
				t.Error(err)
				return
			}
			scriptText := "thrice do\nact\nend\n"
			if err := e.Execute(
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
		})
	}
	wg.Wait()
}

func mustRegisterShared(t *testing.T, e *testscript.Engine, name string, cmd testscript.Cmd) {
	t.Helper()
	if err := e.Register(name, cmd); err != nil {
		t.Fatal(err)
	}
}
