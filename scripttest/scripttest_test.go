// Copyright 2023 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package scripttest_test

import (
	"context"
	"errors"
	"fmt"
	"os"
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
			testscript.CmdUsage{Summary: "skip next to a failing cleanup"},
			func(inv *testscript.Invocation) (testscript.Task, error) {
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
			})); err != nil {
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

func TestAll(t *testing.T) {
	ctx := context.Background()
	engine := scripttest.NewEngine()
	engine.Quiet = !testing.Verbose()
	env := os.Environ()
	scripttest.Test(t, ctx, engine, env, "testdata/*.txtar")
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
