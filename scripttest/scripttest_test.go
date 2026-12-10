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

// TestSkipSurfacesCleanupFailure pins that a cleanup failure joined next to
// a skip is reported: the run skips, and the failure is surfaced to the
// caller's testing.TB as a reported failure.
func TestSkipSurfacesCleanupFailure(t *testing.T) {
	t.Run("script", func(t *testing.T) {
		engine := scripttest.NewEngine()
		s, err := script.NewState(context.Background(), t.TempDir(), os.Environ())
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Register("skip", scripttest.Skip()); err != nil {
			t.Fatal(err)
		}
		if err := engine.Register("scopedskip", script.Command(
			script.CmdUsage{Summary: "skip next to a failing cleanup"},
			func(inv *script.Invocation) (script.WaitFunc, error) {
				return nil, inv.InScope(func(s *script.Scope) error {
					if err := s.OnCleanup(func(context.Context) error {
						return errors.New("release failed")
					}); err != nil {
						return err
					}
					// dispatch the skip through the scope: the real path
					// frames it in a command error
					return s.Invoke(script.Call{Name: "skip", Args: inv.Raw[1:]}).Err
				})
			})); err != nil {
			t.Fatal(err)
		}

		// A recorder isolates scripttest.Run's failure reports: the skip
		// marks the run skipped, and the cleanup failure lands in failures
		// instead of failing this test.
		tb := &tbRecorder{TB: t}
		scripttest.Run(tb, engine, s, "inline.txt", strings.NewReader("scopedskip reason\n"))

		if !tb.Skipped() {
			t.Error("the script did not skip")
		}
		for _, failure := range tb.failures {
			if strings.Contains(failure, "SKIP left a failure behind") && !strings.Contains(failure, "release failed") {
				t.Errorf("the framed skip was misreported as a side failure: %v", failure)
			}
		}
		want := "SKIP left a failure behind: release failed"
		found := false
		for _, failure := range tb.failures {
			if strings.Contains(failure, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("failures = %q; want %q recorded", tb.failures, want)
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
	scripttest.Test(t, ctx, engine, env, "testdata/*.txt")
}

// TestNegatedSkipStopsTheScript pins that the skip outcome is terminal: under
// a '!' prefix it is still a skip, not an expected failure to continue past.
func TestNegatedSkipStopsTheScript(t *testing.T) {
	t.Run("script", func(t *testing.T) {
		engine := scripttest.NewEngine()
		s, err := script.NewState(context.Background(), t.TempDir(), os.Environ())
		if err != nil {
			t.Fatal(err)
		}
		scripttest.Run(t, engine, s, "inline.txt", strings.NewReader("! skip reason\nstop\n"))
		if !t.Skipped() {
			t.Errorf("negated skip did not skip the test")
		}
	})
}
