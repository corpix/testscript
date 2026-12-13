// Tests for the universal with modifier: initializer preparation, block
// execution, nesting and shadowing, disposal, failure, and background
// ownership — all through the public surface.

package testscript_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"git.tatikoma.dev/corpix/testscript"
)

// withResourceHarness registers an `open <name>` initializer: it binds a
// `use` command into the invocation's scope and registers a closing cleanup,
// recording every step. The same acquisition path backs every with test.
func withResourceHarness(t *testing.T) *harness {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "open", testscript.Command(
		testscript.CmdUsage{
			Summary: "bind use and register a cleanup",
			Args:    "name",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			s := inv.Scope()
			if s == nil {
				return nil, errors.New("no scope to prepare")
			}
			name := inv.Args[0]
			if err := s.OnCleanup(func(context.Context) error {
				h.appendLog("close " + name)
				return nil
			}); err != nil {
				return nil, err
			}
			return nil, s.Bind("use", testscript.Command(
				testscript.CmdUsage{
					Summary: "use " + name,
				},
				testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
					h.appendLog("use " + name)
					return nil, nil
				}},
			))
		}},
	))
	return h
}

func TestWithPreparesAndDisposes(t *testing.T) {
	h := withResourceHarness(t)

	h.run(t, "with open first do\nuse\nend\n")
	if want := []string{"use first", "close first"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}

	// The binding lived in with's scope only.
	err := h.runErr(t, "with open first do\nend\nuse\n")
	if !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("error = %v; want the scope's binding gone", err)
	}
}

func TestWithNestsAndShadows(t *testing.T) {
	h := withResourceHarness(t)

	h.run(t, `with open outer do
    use
    with open inner do
        use
    end
    use
end
`)
	want := []string{"use outer", "use inner", "close inner", "use outer", "close outer"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

func TestWithInitializerFailure(t *testing.T) {
	h := withResourceHarness(t)
	mustRegister(t, h, "openfail", testscript.Command(
		testscript.CmdUsage{
			Summary: "register a cleanup, then fail",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			s := inv.Scope()
			if err := s.OnCleanup(func(context.Context) error {
				h.appendLog("close failed")
				return nil
			}); err != nil {
				return nil, err
			}
			return nil, testscript.OperationFailed(errors.New("open boom"))
		}},
	))

	// runErr fails the test when a script it expected to fail succeeds,
	// which pins that the block never ran.
	err := h.runErr(t, "with openfail x do\nuse\nend\nnote unreachable\n")
	if !strings.Contains(err.Error(), "open boom") {
		t.Fatalf("error = %v; want the initializer failure", err)
	}
	if want := []string{"close failed"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want the disposal's cleanup and no block execution", h.log)
	}
}

func TestWithUsage(t *testing.T) {
	err := withResourceHarness(t).runErr(t, "with\n")
	if !strings.Contains(err.Error(), "usage") {
		t.Fatalf("error = %v; want the missing initializer rejected", err)
	}
	err = withResourceHarness(t).runErr(t, "with open first\n")
	if !strings.Contains(err.Error(), "command has no block") {
		t.Fatalf("error = %v; want the missing block rejected", err)
	}
}

func TestWithOwnsBlockOperations(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "open", testscript.Command(
		testscript.CmdUsage{
			Summary: "register a cleanup",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			s := inv.Scope()
			return nil, s.OnCleanup(func(context.Context) error {
				h.appendLog("close")
				return nil
			})
		}},
	))

	err := h.runErr(t, "with open do\nworker &w\nend\n")
	if !strings.Contains(err.Error(), `"w"`) || !strings.Contains(err.Error(), "scope is closing") {
		t.Fatalf("error = %v; want the disposal-canceled worker reported", err)
	}
	want := []string{"start w", "cause scope is closing", "close"}
	if got := strings.Join(h.log, "|"); got != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", got, strings.Join(want, "|"))
	}
}

func TestWithBackgroundFormRejected(t *testing.T) {
	h := withResourceHarness(t)

	err := h.runErr(t, "with open first &session do\nuse\nend\n")
	if !strings.Contains(err.Error(), "command cannot be run in background") {
		t.Fatalf("error = %v; want the background form rejected", err)
	}
}

func TestWithPropagatesControlOutcome(t *testing.T) {
	h := withResourceHarness(t)

	out := h.run(t, "with open first do\nstop\nend\nnote unreachable\n")
	if strings.Contains(out, "unreachable") {
		t.Errorf("transcript = %q; want the stop to end the script", out)
	}
	if want := []string{"close first"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want the disposal's cleanup", h.log)
	}
}
