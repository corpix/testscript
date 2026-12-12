// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package scripttest adapts the script engine for use in tests.
package scripttest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"git.tatikoma.dev/corpix/testscript"
	"golang.org/x/tools/txtar"
)

// NewEngine returns an Engine configured with the [DefaultCmds] and
// [DefaultConds] of this package.
func NewEngine() *testscript.Engine {
	engine := testscript.NewEngine()
	for name, cmd := range DefaultCmds() {
		_ = engine.Register(name, cmd) // configuration: cannot fail before Execute
	}
	for name, cond := range DefaultConds() {
		_ = engine.RegisterCond(name, cond)
	}
	return engine
}

// DefaultCmds returns a set of broadly useful script commands.
//
// This set includes all of the commands in testscript.DefaultCmds,
// as well as a "skip" command that halts the script and causes the
// testing.TB passed to Run to be skipped.
func DefaultCmds() map[string]testscript.Cmd {
	cmds := testscript.DefaultCmds()
	cmds["skip"] = Skip()
	return cmds
}

// DefaultConds returns a set of broadly useful script conditions.
//
// This set includes all of the conditions in testscript.DefaultConds,
// as well as:
//
//   - Conditions of the form "exec:foo" are active when the executable "foo" is
//     found in the test process's PATH, and inactive when the executable is
//     not found.
//
//   - "short" is active when testing.Short() is true.
//
//   - "verbose" is active when testing.Verbose() is true.
func DefaultConds() map[string]testscript.Cond {
	conds := testscript.DefaultConds()
	conds["exec"] = CachedExec()
	conds["short"] = testscript.BoolCondition("testing.Short()", testing.Short())
	conds["verbose"] = testscript.BoolCondition("testing.Verbose()", testing.Verbose())
	return conds
}

// Run runs the script from the given filename starting at the given initial state.
// When the script completes, Run closes the state.
func Run(t testing.TB, e *testscript.Engine, s *testscript.State, filename string, testScript io.Reader) {
	t.Helper()
	err := func() (err error) {
		log := new(strings.Builder)
		log.WriteString("\n") // Start output on a new line for consistent indentation.

		// Defer writing to the test log in case the script engine panics during execution,
		// but write the log before we write the final "skip" or "FAIL" line.
		t.Helper()
		defer func() {
			t.Helper()

			if closeErr := s.CloseAndWait(log); err == nil {
				err = closeErr
			}

			// Surface recorded warnings: the host never fails because of
			// them, but a migration should see them in the test log.
			for _, w := range s.Warnings() {
				t.Log(w)
			}

			if log.Len() > 0 {
				t.Log(strings.TrimSuffix(log.String(), "\n"))
			}
		}()

		if testing.Verbose() {
			// Add the environment to the start of the script log.
			for _, kv := range s.Environ() {
				s.Logf("%s\n", kv)
			}
			s.Logf("\n")
		}

		return e.Execute(s, filename, bufio.NewReader(testScript), log)
	}()

	// A skip is a control outcome: only a pure skip — one that carries no
	// other failure, such as a cleanup failure joined next to it — ends the
	// script cleanly. An impure skip fails the script with both outcomes
	// preserved.
	var skip skipError
	if errors.As(err, &skip) && pureSkipOutcome(err) {
		if skip.msg == "" {
			t.Skip("SKIP")
		} else {
			t.Skipf("SKIP: %v", skip.msg)
		}
		return
	}
	if err != nil {
		t.Errorf("FAIL: %v", err)
	}
}

// pureSkipOutcome reports whether every leaf of err's unwrap tree is a skip
// outcome: the error carries nothing besides the skip, so the script can end
// cleanly. An error that carries a skip together with any other failure —
// a cleanup failure joined by its scope, for one — is not pure and fails
// the testscript.
func pureSkipOutcome(err error) bool {
	if err == nil {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, member := range joined.Unwrap() {
			if !pureSkipOutcome(member) {
				return false
			}
		}
		return true
	}
	if u, ok := err.(interface{ Unwrap() error }); ok {
		return pureSkipOutcome(u.Unwrap())
	}
	var skip skipError
	return errors.As(err, &skip)
}

// Skip returns a sentinel error that causes Run to mark the test as skipped.
func Skip() testscript.Cmd {
	return testscript.Command(
		testscript.CmdUsage{
			Summary: "skip the current test",
			Args:    "[msg]",
		}, testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			args := inv.Args
			if len(args) > 1 {
				return nil, testscript.ErrUsage
			}
			if len(args) == 0 {
				return nil, skipError{""}
			}
			return nil, skipError{args[0]}
		}})
}

type skipError struct {
	msg string
}

func (s skipError) Error() string {
	if s.msg == "" {
		return "skip"
	}
	return s.msg
}

// CachedExec returns a Condition that reports whether the PATH of the test
// binary itself (not the script's current environment) contains the named
// executable.
func CachedExec() testscript.Cond {
	return testscript.CachedCondition(
		"<suffix> names an executable in the test binary's PATH",
		func(name string) (bool, error) {
			_, err := exec.LookPath(name)
			return err == nil, nil
		})
}

func Test(t *testing.T, ctx context.Context, engine *testscript.Engine, env []string, pattern string) {
	gracePeriod := 100 * time.Millisecond
	if deadline, ok := t.Deadline(); ok {
		timeout := time.Until(deadline)

		// If time allows, increase the termination grace period to 5% of the
		// remaining time.
		if gp := timeout / 20; gp > gracePeriod {
			gracePeriod = gp
		}

		// When we run commands that execute subprocesses, we want to reserve two
		// grace periods to clean up. We will send the first termination signal when
		// the context expires, then wait one grace period for the process to
		// produce whatever useful output it can (such as a stack trace). After the
		// first grace period expires, we'll escalate to os.Kill, leaving the second
		// grace period for the test function to record its output before the test
		// process itself terminates.
		timeout -= 2 * gracePeriod

		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		t.Cleanup(cancel)
	}

	files, _ := filepath.Glob(pattern)
	if len(files) == 0 {
		t.Fatal("no testdata")
	}
	for _, file := range files {
		file := file
		name := strings.TrimSuffix(filepath.Base(file), ".txtar")
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workdir := t.TempDir()
			s, err := testscript.NewState(ctx, workdir, env)
			if err != nil {
				t.Fatal(err)
			}

			// Unpack archive.
			a, err := txtar.ParseFile(file)
			if err != nil {
				t.Fatal(err)
			}
			initScriptDirs(t, s)
			if err := s.ExtractFiles(a); err != nil {
				t.Fatal(err)
			}

			t.Log(time.Now().UTC().Format(time.RFC3339))
			work, _ := s.LookupEnv("WORK")
			t.Logf("$WORK=%s", work)

			// Note: Do not use filepath.Base(file) here:
			// editors that can jump to file:line references in the output
			// will work better seeing the full path relative to cmd/go
			// (where the "go test" command is usually run).
			Run(t, engine, s, file, bytes.NewReader(a.Comment))
		})
	}
}

func initScriptDirs(t testing.TB, s *testscript.State) {
	must := func(err error) {
		if err != nil {
			t.Helper()
			t.Fatal(err)
		}
	}

	work := s.Getwd()
	must(s.Setenv("WORK", work))
	must(os.MkdirAll(filepath.Join(work, "tmp"), 0777))
	must(s.Setenv(tempEnvName(), filepath.Join(work, "tmp")))
}

func tempEnvName() string {
	switch runtime.GOOS {
	case "windows":
		return "TMP"
	case "plan9":
		return "TMPDIR" // actually plan 9 doesn't have one at all but this is fine
	default:
		return "TMPDIR"
	}
}
