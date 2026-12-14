package scripttest_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"git.tatikoma.dev/corpix/testscript"
	"git.tatikoma.dev/corpix/testscript/scripttest"
)

// TestSkipWithCleanupFailureFailsTheScript pins that a skip next to a
// cleanup failure is not a pure control outcome: the script fails with both
// outcomes preserved instead of being skipped.
func TestSkipWithCleanupFailureFailsTheScript(t *testing.T) {
	t.Run("script", func(t *testing.T) {
		engine := scripttest.NewEngine()
		s, err := testscript.NewState(context.Background(), t.TempDir(), os.Environ())
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Register("skip", scripttest.Skip()); err != nil {
			t.Fatal(err)
		}
		if err := engine.Register("scopedskip", testscript.Command(
			testscript.CmdUsage{
				Summary: "skip next to a failing cleanup",
			},
			testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
				return nil, inv.InScope(func(s *testscript.Scope) error {
					if err := s.OnCleanup(func(context.Context) error {
						return errors.New("release failed")
					}); err != nil {
						return err
					}
					// dispatch the skip through the scope: the real path
					// frames it in a command error. All raw arguments are
					// the skip command's arguments.
					return inv.Invoke(testscript.Call{Scope: s, Name: "skip", Args: inv.Raw}).Err
				})
			}},
		)); err != nil {
			t.Fatal(err)
		}

		// A recorder isolates scripttest.Run's failure reports: the impure
		// skip lands in failures instead of failing this test.
		tb := &tbRecorder{TB: t}
		scripttest.Run(tb, engine, s, "inline.txt", strings.NewReader("scopedskip reason\n"))

		if tb.Skipped() {
			t.Error("an impure skip skipped the script; want a failure")
		}
		foundSkip, foundCleanup := false, false
		for _, failure := range tb.failures {
			if strings.Contains(failure, "skip reason") {
				foundSkip = true
			}
			if strings.Contains(failure, "cleanup: release failed") {
				foundCleanup = true
			}
		}
		if !foundSkip || !foundCleanup {
			t.Errorf("failures = %q; want the skip and the cleanup failure preserved", tb.failures)
		}
	})
}

// TestPureSkipSkipsCleanly pins the control side: a skip that carries no
// other failure skips the script without reported failures.
func TestPureSkipSkipsCleanly(t *testing.T) {
	t.Run("script", func(t *testing.T) {
		engine := scripttest.NewEngine()
		s, err := testscript.NewState(context.Background(), t.TempDir(), os.Environ())
		if err != nil {
			t.Fatal(err)
		}

		tb := &tbRecorder{TB: t}
		scripttest.Run(tb, engine, s, "inline.txt", strings.NewReader("skip reason\n"))

		if !tb.Skipped() {
			t.Error("the script did not skip")
		}
		if len(tb.failures) != 0 {
			t.Errorf("failures = %q; want none", tb.failures)
		}
	})
}

// tbRecorder isolates the failure reports of scripttest.Run: reports land in
// failures and the skip is recorded, instead of failing the surrounding test
// or ending it through FailNow.
type tbRecorder struct {
	testing.TB
	failures []string
	skipped  bool
	logs     []string
}

func (r *tbRecorder) Log(args ...any) {
	r.TB.Log(args...)
	for _, a := range args {
		r.logs = append(r.logs, fmt.Sprint(a))
	}
}

func (r *tbRecorder) Logf(format string, args ...any) {
	r.TB.Logf(format, args...)
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}

func (r *tbRecorder) Error(args ...any) {
	r.failures = append(r.failures, fmt.Sprint(args...))
}

func (r *tbRecorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func (r *tbRecorder) Fatal(args ...any) {
	r.failures = append(r.failures, fmt.Sprint(args...))
}

func (r *tbRecorder) Fatalf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func (r *tbRecorder) Skip(args ...any) {
	r.skipped = true
}

func (r *tbRecorder) Skipf(format string, args ...any) {
	r.skipped = true
}

func (r *tbRecorder) Skipped() bool {
	return r.skipped
}

// TestRunSurfacesWarnings pins that scripttest.Run reports recorded
// deprecation warnings through the test log: the transcript may be dropped
// by quiet sections, but the host always sees what a migration would need.
func TestRunSurfacesWarnings(t *testing.T) {
	engine := scripttest.NewEngine()
	s, err := testscript.NewState(context.Background(), t.TempDir(), os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Register("oldway", testscript.Command(
		testscript.CmdUsage{
			Summary: "use the deprecated form",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			inv.Deprecate("write newway instead")
			return nil, nil
		}},
	)); err != nil {
		t.Fatal(err)
	}

	tb := &tbRecorder{TB: t}
	scripttest.Run(tb, engine, s, "inline.txt", strings.NewReader("oldway\n"))

	// The exact entry pins the surfacing against a duplicated filename
	// prefix (the warning's own String carries the location).
	want := "inline.txt:1: deprecated: write newway instead"
	if !slices.Contains(tb.logs, want) {
		t.Errorf("logs = %q; want the exact warning entry %q", tb.logs, want)
	}
}

// TestIterSkipRestoresAndSkips pins that a skip inside an iteration block
// is a pure control outcome: it ends the script as a skip, and the
// iteration variable is restored on the way out.
func TestIterSkipRestoresAndSkips(t *testing.T) {
	t.Run("script", func(t *testing.T) {
		engine := scripttest.NewEngine()
		s, err := testscript.NewState(context.Background(), t.TempDir(), os.Environ())
		if err != nil {
			t.Fatal(err)
		}

		tb := &tbRecorder{TB: t}
		scripttest.Run(tb, engine, s, "inline.txt", strings.NewReader(
			"env ITEM=original\niter values ITEM first do\nskip reason\nend\necho unreachable\n"))

		if !tb.Skipped() {
			t.Error("the skip inside the iteration did not skip the script")
		}
		if len(tb.failures) != 0 {
			t.Errorf("failures = %q; want a pure skip", tb.failures)
		}
		if v, ok := s.LookupEnv("ITEM"); !ok || v != "original" {
			t.Errorf("ITEM = %q, %v; want the original value restored", v, ok)
		}
	})
}

// TestMatchSkipInsideBranch pins that a skip inside a selected branch is a
// pure control outcome: it ends the script as a skip, propagating through
// match untouched.
func TestMatchSkipInsideBranch(t *testing.T) {
	t.Run("script", func(t *testing.T) {
		engine := scripttest.NewEngine()
		s, err := testscript.NewState(context.Background(), t.TempDir(), os.Environ())
		if err != nil {
			t.Fatal(err)
		}

		tb := &tbRecorder{TB: t}
		scripttest.Run(tb, engine, s, "inline.txt", strings.NewReader(
			"match x do\ncase x do\nskip reason\nend\ncase y do\necho unreachable\nend\nend\necho unreachable\n"))

		if !tb.Skipped() {
			t.Error("the skip inside the branch did not skip the script")
		}
		if len(tb.failures) != 0 {
			t.Errorf("failures = %q; want a pure skip", tb.failures)
		}
	})
}

func TestAll(t *testing.T) {
	ctx := context.Background()
	engine := scripttest.NewEngine()
	engine.Quiet = !testing.Verbose()
	registerResourceExtension(t, engine)
	env := os.Environ()
	scripttest.Test(t, ctx, engine, env, "testdata/*.txtar")
}

// demoResource is the synthetic session resource shared by the composition
// fixtures: one acquisition path, two exposure styles.
type demoResource struct {
	name   string
	closed bool
}

func (r *demoResource) close() { r.closed = true }

// registerResourceExtension installs the `resource` command. The same
// acquisition logic serves both styles: a background open —
// `resource open <name> &ref` — publishes the resource on the operation, and
// consumers resolve it by reference; a foreground open inside with binds the
// session's commands into the scope and registers the closing cleanup.
func registerResourceExtension(t *testing.T, engine *testscript.Engine) {
	t.Helper()
	err := engine.Register("resource", testscript.Command(
		testscript.CmdUsage{
			Summary: "manage a demo session resource",
			Args:    "open <name> | inspect *ref | execute *ref <action>",
			// The background form starts a task; the foreground forms
			// answer inline — Both serves both modes with one handler.

		}, testscript.Both(func(inv *testscript.Invocation) (testscript.Task, error) {
			if len(inv.Args) == 0 {
				return nil, testscript.ErrUsage
			}
			switch inv.Args[0] {
			case "open":
				if len(inv.Args) != 2 {
					return nil, testscript.ErrUsage
				}
				res := &demoResource{name: inv.Args[1]}
				if inv.Background {
					// Operation-owned: the engine runs the registered
					// cleanup at the operation's end, after cancellation.
					if err := inv.OnCleanup(func(context.Context) error {
						res.close()
						return nil
					}); err != nil {
						res.close()
						return nil, err
					}
					if err := inv.Publish(res); err != nil {
						return nil, err
					}
					return func(ctx context.Context) (string, string, error) {
						<-ctx.Done()
						return "", "", ctx.Err()
					}, nil
				}
				// Lexical style: bind the session's commands into the
				// caller's scope; the cleanup closes the resource.
				s := inv.Scope()
				if s == nil {
					return nil, errors.New("no scope to prepare")
				}
				if err := s.OnCleanup(func(context.Context) error {
					res.close()
					return nil
				}); err != nil {
					return nil, err
				}
				if err := s.Bind("inspect", testscript.Command(
					testscript.CmdUsage{
						Summary: "inspect the session",
					},
					testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
						return inline("inspect " + res.name)
					}},
				)); err != nil {
					return nil, err
				}
				return nil, s.Bind("execute", testscript.Command(
					testscript.CmdUsage{
						Summary: "execute an action on the session",
						Args:    "<action>",
					},
					testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
						if len(inv.Args) != 1 {
							return nil, testscript.ErrUsage
						}
						return inline("execute " + res.name + ": " + inv.Args[0])
					}},
				))
			case "inspect":
				if len(inv.Args) != 2 {
					return nil, testscript.ErrUsage
				}
				op, err := inv.ResolveRef(inv.Raw[1])
				if err != nil {
					return nil, err
				}
				v, available := op.Resource()
				res, ok := v.(*demoResource)
				if !available || !ok {
					return nil, testscript.ErrUsage
				}
				return inline("inspect " + res.name)
			case "execute":
				if len(inv.Args) != 3 {
					return nil, testscript.ErrUsage
				}
				op, err := inv.ResolveRef(inv.Raw[1])
				if err != nil {
					return nil, err
				}
				v, available := op.Resource()
				res, ok := v.(*demoResource)
				if !available || !ok {
					return nil, testscript.ErrUsage
				}
				return inline("execute " + res.name + ": " + inv.Args[2])
			default:
				return nil, testscript.ErrUsage
			}
		})))
	if err != nil {
		t.Fatal(err)
	}
}

// inline answers a foreground invocation synchronously: the task runs in the
// calling goroutine and its output lands in the state's stdout buffer.
func inline(out string) (testscript.Task, error) {
	return func(context.Context) (string, string, error) {
		return out + "\n", "", nil
	}, nil
}

// TestNegatedSkipStopsTheScript pins that the skip outcome is terminal: under
// a '!' prefix it is still a skip, not an expected failure to continue past.
func TestNegatedSkipStopsTheScript(t *testing.T) {
	t.Run("script", func(t *testing.T) {
		engine := scripttest.NewEngine()
		s, err := testscript.NewState(context.Background(), t.TempDir(), os.Environ())
		if err != nil {
			t.Fatal(err)
		}
		scripttest.Run(t, engine, s, "inline.txt", strings.NewReader("! skip reason\nstop\n"))
		if !t.Skipped() {
			t.Errorf("negated skip did not skip the test")
		}
	})
}
