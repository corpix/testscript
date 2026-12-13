// Scope validation: temporary command bindings, lexical shadowing, scope
// values, disposal, and scope-aware help, driven through the public surface.

package testscript_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"git.tatikoma.dev/corpix/testscript"
)

// scopedCmd binds an inner command over the named binding for the duration
// of the nested execution of a command:
//
//	scoped describe describe     // runs describe under the inner binding
//	scoped describe help describe // runs help while describe is shadowed
type scopedCmd struct {
	h     *harness
	inner testscript.Cmd
}

func (m *scopedCmd) Handlers() testscript.Handlers {
	return testscript.Handlers{Foreground: m.Run}
}

func (m *scopedCmd) Usage() *testscript.CmdUsage {
	return &testscript.CmdUsage{
		Summary: "run a command under a shadowing binding",
		Args:    "<binding> <command> [arg...]",
	}
}

func (m *scopedCmd) Run(inv *testscript.Invocation) (testscript.Task, error) {
	if len(inv.Args) < 2 {
		return nil, testscript.ErrUsage
	}
	return nil, inv.InScope(func(s *testscript.Scope) error {
		if err := s.Bind(inv.Args[0], m.inner); err != nil {
			return err
		}
		return inv.Invoke(testscript.Call{Scope: s, Name: inv.Args[1], Args: inv.Raw[2:]}).Err
	})
}

func recorder(h *harness, label string) testscript.Cmd {
	return testscript.Command(
		testscript.CmdUsage{
			Summary: label,
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			h.log = append(h.log, label)
			return nil, nil
		}},
	)
}

func TestScopedCommandShadowing(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "describe", recorder(h, "base"))
	mustRegister(t, h, "scoped", &scopedCmd{h: h, inner: recorder(h, "inner")})

	h.run(t, "describe\nscoped describe describe\ndescribe\n")

	want := []string{"base", "inner", "base"}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

func TestScopeBindDuplicateIsAnError(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "bindtwice", testscript.Command(
		testscript.CmdUsage{
			Summary: "bind the same name twice in one scope",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				if err := s.Bind("describe", recorder(h, "first")); err != nil {
					return err
				}
				return s.Bind("describe", recorder(h, "second"))
			})
		}},
	))

	err := h.runErr(t, "bindtwice\n")
	if !strings.Contains(err.Error(), "already bound") {
		t.Fatalf("error = %v; want a collision error", err)
	}
}

// TestScopeValues pins that a scope carries programmatic values to nested
// commands, that a nested scope reads the value through its parent, and that
// the value is gone outside the scope.
func TestScopeValues(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "provide", testscript.Command(
		testscript.CmdUsage{
			Summary: "store a value in the scope, then run the named command",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				if err := s.SetValue("handle", "thing"); err != nil {
					return err
				}
				// run the rest inside a nested scope: it reads the value
				// through its parent. The whole raw argument list names the
				// nested command and its arguments.
				return inv.Invoke(testscript.Call{Scope: s, Name: "nested", Args: inv.Raw}).Err
			})
		}},
	))
	mustRegister(t, h, "nested", testscript.Command(
		testscript.CmdUsage{
			Summary: "run the named command in a nested scope",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				return inv.Invoke(testscript.Call{Scope: s, Name: inv.Args[0], Args: inv.Raw[1:]}).Err
			})
		}},
	))
	mustRegister(t, h, "use", testscript.Command(
		testscript.CmdUsage{
			Summary: "report the scope value",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			v, ok := inv.Value("handle")
			h.log = append(h.log, fmt.Sprintf("%v %v", v, ok))
			return nil, nil
		}},
	))
	h.run(t, "provide use\nuse\n")

	want := []string{"thing true", "<nil> false"}
	if strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
}

// TestDisposedScopeIsInert pins that a scope handle kept past its InScope
// callback no longer has effects.
func TestDisposedScopeIsInert(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	var kept *testscript.Scope
	mustRegister(t, h, "keep", testscript.Command(
		testscript.CmdUsage{
			Summary: "retain the scope",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				kept = s
				return nil
			})
		}},
	))
	var invokeErr error
	mustRegister(t, h, "invokekept", testscript.Command(
		testscript.CmdUsage{
			Summary: "execute a command governed by the retained scope",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			// The outcome is asserted below; the script continues either way.
			invokeErr = inv.Invoke(testscript.Call{Scope: kept, Name: "describe"}).Err
			return nil, nil
		}},
	))
	h.run(t, "keep\ninvokekept\n")

	if err := kept.Bind("describe", recorder(h, "late")); err == nil {
		t.Error("Bind on a disposed scope succeeded")
	}
	if err := kept.SetValue("k", "v"); err == nil {
		t.Error("SetValue on a disposed scope succeeded")
	}
	if invokeErr == nil {
		t.Error("execution governed by a disposed scope succeeded")
	}
	if names := kept.Names(); names != nil {
		t.Errorf("Names on a disposed scope = %q; want nil", names)
	}
	if v, ok := kept.Value("k"); ok {
		t.Errorf("Value on a disposed scope = %q; want not-found", v)
	}
	if len(h.log) != 0 {
		t.Errorf("a disposed scope still ran commands: %q", h.log)
	}
}

// TestScopeAwareHelp pins that help describes the bindings the invocation
// sees: the shadowing binding inside the scope, the engine binding outside.
func TestScopeAwareHelp(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "describe", testscript.Command(
		testscript.CmdUsage{
			Summary: "base describe",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) { return nil, nil }},
	))
	mustRegister(t, h, "scoped", &scopedCmd{h: h, inner: testscript.Command(
		testscript.CmdUsage{
			Summary: "inner describe",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) { return nil, nil }},
	)})

	transcript := h.run(t, "scoped describe help describe\nhelp describe\n")

	// The scoped help lists the inner binding; the outer help, running after
	// the scope is disposed, lists the engine binding again.
	inner := strings.Index(transcript, "inner describe")
	base := strings.Index(transcript, "base describe")
	if inner < 0 || base < 0 {
		t.Fatalf("transcript:\n%s\nwant both bindings", transcript)
	}
	if inner > base {
		t.Errorf("transcript:\n%s\nwant the inner binding before the base binding", transcript)
	}
}

// TestInvocationScope pins that a command dispatched under a selected scope
// observes that scope through [Invocation.Scope]: what it registers there is
// visible to sibling dispatches under the same scope, and gone after its
// disposal.
func TestInvocationScope(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	var selected *testscript.Scope
	mustRegister(t, h, "opener", testscript.Command(
		testscript.CmdUsage{
			Summary: "open a scope and run the body in it",
			Block:   "<action...>",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				selected = s
				return inv.Invoke(testscript.Call{Scope: s, Block: inv.Block()}).Err
			})
		}},
	))
	mustRegister(t, h, "prepare", testscript.Command(
		testscript.CmdUsage{
			Summary: "record the scope and bind into it",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			s := inv.Scope()
			selected = s
			if err := s.SetValue("who", "prepared"); err != nil {
				return nil, err
			}
			return nil, s.Bind("use", testscript.Command(
				testscript.CmdUsage{
					Summary: "use the prepared scope",
				},
				testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
					v, _ := inv.Value("who")
					h.appendLog("use " + fmt.Sprint(v))
					return nil, nil
				}},
			))
		}},
	))
	mustRegister(t, h, "checks", testscript.Command(
		testscript.CmdUsage{
			Summary: "check the observed scope",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			if inv.Scope() == nil || inv.Scope() != selected {
				return nil, errors.New("the dispatch did not observe the selected scope")
			}
			return nil, nil
		}},
	))

	h.run(t, "opener do\nchecks\nprepare\nchecks\nuse\nend\n")
	if want := []string{"use prepared"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}
	// After the scope's disposal the same dispatch resolves nothing.
	err := h.runErr(t, "opener do\nend\nuse\n")
	if !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("error = %v; want the disposed scope's binding gone", err)
	}
}
