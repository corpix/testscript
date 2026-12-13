// Tests for operation references: the *name notation's lexical rules, its
// resolution through the invocation's scope chain, the hard-error contract
// for unknown references, and the reference forms of wait and cancel.

package testscript_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"git.tatikoma.dev/corpix/testscript"
)

type refSession struct{ name string }

// refHarness registers `openres &name` (publishes a session resource in the
// background) and `use *ref` (resolves the reference and reads the
// published resource).
func refHarness(t *testing.T) *harness {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "openres", testscript.Command(
		testscript.CmdUsage{
			Summary: "publish a session resource",
		},
		testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if err := inv.Publish(&refSession{name: inv.OperationName}); err != nil {
				return nil, err
			}
			return func(ctx context.Context) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			}, nil
		}),
	))
	mustRegister(t, h, "use", testscript.Command(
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
				return nil, errors.New("resource unavailable")
			}
			h.appendLog("use " + v.(*refSession).name)
			return nil, nil
		}},
	))
	return h
}

func TestReferenceResolution(t *testing.T) {
	h := refHarness(t)

	mustRegister(t, h, "noop", testscript.Command(
		testscript.CmdUsage{
			Summary: "do nothing",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) { return nil, nil }},
	))

	h.run(t, "openres &s\nuse *s\nuse *s\n")
	if want := []string{"use s", "use s"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q", h.log, want)
	}

	// Resolution walks the scope chain: a dispatch inside a nested scope
	// reaches the operation started outside it.
	h.run(t, "with noop do\nuse *s\nend\n")
	if want := []string{"use s", "use s", "use s"}; strings.Join(h.log, "|") != strings.Join(want, "|") {
		t.Errorf("log = %q; want %q: the reference resolves through the scope chain", h.log, want)
	}
}

func TestReferenceUnknownIsTerminal(t *testing.T) {
	// An unknown reference is a hard error: no expectation covers it, and
	// the script stops. runErr fails the test when a script it expected to
	// fail succeeds, which is the real pin.
	err := refHarness(t).runErr(t, "use *nosuch\nnote unreachable\n")
	if !strings.Contains(err.Error(), `unknown operation "nosuch"`) {
		t.Fatalf("error = %v; want the unknown reference reported", err)
	}

	// A negated expectation cannot cover it either.
	err = refHarness(t).runErr(t, "! use *nosuch\nnote unreachable\n")
	if !strings.Contains(err.Error(), `unknown operation "nosuch"`) || strings.Contains(err.Error(), "unreachable") {
		t.Errorf("error = %v; want the unknown reference terminal under !", err)
	}
}

func TestReferenceLexicalRules(t *testing.T) {
	for _, script := range []string{
		"use nosuch",      // a bare name is not a reference
		"use '*nosuch'",   // quoting escapes the notation
		"use *nosuch.txt", // a dot is not an operation name
		"use *9lives",     // names do not start with a digit
		"use *",           // no name at all
	} {
		err := refHarness(t).runErr(t, script+"\n")
		if !errors.Is(err, testscript.ErrUsage) {
			t.Errorf("script %q: error = %v; want a usage error", script, err)
		}
		if !strings.Contains(err.Error(), "not an operation reference") {
			t.Errorf("script %q: error = %v; want the non-reference rejected", script, err)
		}
	}
}

func TestWaitAndCancelTakeReferences(t *testing.T) {
	h := newOperationHarness(t)
	mustRegister(t, h, "wait", testscript.Wait())
	mustRegister(t, h, "cancel", testscript.Cancel())

	// References compose with the built-ins.
	h.run(t, "worker &w\ncancel *w\nwait *w\nprobe w\n")
	if want := []string{
		"start w",
		"cause canceled by request",
		"unknown w",
	}; strings.Join(
		h.log,
		"|",
	) != strings.Join(
		want,
		"|",
	) {
		t.Errorf("log = %q; want %q", h.log, want)
	}

	// A star-shaped token whose expansion is not a reference was meant as
	// one: a usage error, not a bare-name fallback. `wait *$x` carries the
	// star in the raw text; `wait $x` and `cancel $x` carry it only after
	// expansion. All three were meant as references.
	err := refHarness(t).runErr(t, "env x=*a\nwait *$x\n")
	if !errors.Is(err, testscript.ErrUsage) || !strings.Contains(err.Error(), "not an operation reference") {
		t.Errorf("error = %v; want the star-shaped expansion rejected", err)
	}
	err = refHarness(t).runErr(t, "env x=*a\nwait $x\n")
	if !errors.Is(err, testscript.ErrUsage) || !strings.Contains(err.Error(), "not an operation reference") {
		t.Errorf("error = %v; want the star-shaped expansion rejected", err)
	}
	err = refHarness(t).runErr(t, "env x=*a\ncancel $x\n")
	if !errors.Is(err, testscript.ErrUsage) || !strings.Contains(err.Error(), "not an operation reference") {
		t.Errorf("error = %v; want the star-shaped expansion rejected", err)
	}

	// A bare name still works and warns per statement; the reference form
	// warns nothing. Cancel is idempotent on a completed operation, so the
	// same bare statement runs twice — on distinct lines, so two warnings.
	h.run(t, "worker &v\ncancel v\ncancel v\n")
	warnings := h.state.Warnings()
	if len(warnings) != 2 {
		t.Fatalf("warnings = %v; want one deprecation per bare-name statement", warnings)
	}
	for i, w := range warnings {
		if w.Kind != testscript.Deprecated || !strings.Contains(w.Message, `write *v`) {
			t.Errorf("warnings[%d] = %v; want the reference spelling", i, w)
		}
	}
}
