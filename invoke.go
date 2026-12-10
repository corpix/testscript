// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package script

import (
	"errors"
	"fmt"
)

// An Invocation carries everything one execution of a command needs: the state
// it runs in, its arguments (raw and expanded), and the statement it was
// invoked as.
//
// An Invocation is created by the dispatcher for each execution, whether the
// command originated in a script statement or in a programmatic invocation.
// Handlers may retain an Invocation, and its Args and Raw slices, until the
// WaitFunc returned from the same execution has returned; they must not modify
// the slices.
type Invocation struct {
	// State is the state of the script in which the command runs.
	State *State

	// Args holds the command's arguments, with variables expanded.
	Args []string

	// Raw holds the command's arguments as written, unexpanded. Handlers that
	// forward arguments to other commands pass Raw values on, so that the
	// receiving command's own expansion rules apply.
	Raw []Arg

	// engine is the engine whose command registry resolved the statement.
	engine *Engine

	// stmt is the statement this invocation executes. Statements parsed from
	// a script carry a source location; statements built programmatically
	// may not.
	stmt *stmt
}

// maxInvokeDepth bounds how deeply commands may invoke other commands.
// It exists to turn runaway recursion into an error instead of unbounded
// memory growth; legitimate recursion stays well below it.
const maxInvokeDepth = 100

// Invoke runs the command registered under name with the given raw arguments,
// as a nested invocation in the same script state.
//
// The arguments are expanded by the invoked command's own rules — including
// its RegexpArgs declaration — exactly as if they had been written on a script
// line. Pass forwarded [Invocation.Raw] fragments to preserve quoting, and
// [Literal] for arguments computed programmatically, which are never expanded.
//
// The nested invocation runs synchronously in the calling goroutine. It
// expects success: no conditions are evaluated and no negation is applied, so
// a failing command comes back as a classified error that the caller can
// inspect, propagate, or handle. Its output goes to the state's stdout and
// stderr buffers and its log, exactly as for a foreground statement, and
// mutations the invoked command makes to the state persist after Invoke
// returns.
//
// Invoke does not create isolation, ownership, or cleanup boundaries: it is a
// frame in the dispatcher, not a scope.
//
// Like every other access to the state, Invoke must run on the goroutine that
// is executing the script — from Run or a WaitFunc of one of that state's
// executions; concurrent use races on the state.
func (inv *Invocation) Invoke(name string, args ...Arg) error {
	if inv.engine == nil {
		return internal(errors.New("no engine configured"))
	}
	st := &stmt{
		file: inv.stmt.file,
		line: inv.stmt.line,
		name: name,
		args: args,
	}
	return inv.engine.dispatch(inv.State, st)
}

// dispatch executes a single parsed statement. It is the only path by which a
// command runs: statements read from a script and programmatic invocations
// both go through it, and it owns condition evaluation, command resolution,
// argument preparation, handler invocation, output handling, and result
// evaluation.
//
// The returned error is always positioned: command failures are wrapped in a
// *CommandError carrying the statement's location (if any) and expanded
// arguments; errors from condition evaluation carry the statement's location
// when it has one.
//
// Handlers run synchronously in the calling goroutine.
func (e *Engine) dispatch(s *State, st *stmt) error {
	// The nesting bound lives on the state, not on the frames, so it holds
	// even when a handler invokes through a frame it retained from an
	// earlier execution.
	if s.invokeDepth >= maxInvokeDepth {
		return st.locate(internal(errors.New("command invocation nested too deeply")))
	}
	s.invokeDepth++
	defer func() { s.invokeDepth-- }()

	ok, err := e.conditionsActive(s, st.conds)
	if err != nil {
		return st.locate(internal(err))
	}
	if !ok {
		s.Logf("[condition not met]\n")
		return nil
	}

	inv := &Invocation{
		State:  s,
		Raw:    st.args,
		engine: e,
		stmt:   st,
	}

	if impl := e.Cmds[st.name]; impl != nil {
		// Determine which arguments the command interprets as regular
		// expressions, then expand variables in the arguments.
		var regexpArgs []int
		if usage := impl.Usage(); usage.RegexpArgs != nil {
			regexpArgs = usage.RegexpArgs(argTexts(st.args)...)
		}
		inv.Args = expandArgs(s, st.args, regexpArgs)
		return inv.run(impl)
	}

	// Unknown command: expand the arguments anyway, so that the error names
	// them as the script wrote them, expanded.
	inv.Args = expandArgs(s, st.args, nil)
	return inv.fail(internal(errors.New("unknown command")))
}

// run invokes the command implementation and evaluates its outcome.
func (inv *Invocation) run(impl Cmd) error {
	s, st := inv.State, inv.stmt

	async := impl.Usage().Async
	if st.background && !async {
		return inv.fail(internal(errors.New("command cannot be run in background")))
	}

	wait, runErr := impl.Run(inv)
	if wait == nil {
		if async && runErr == nil {
			return inv.fail(internal(errors.New("internal error: async command returned a nil WaitFunc")))
		}
		return evaluate(inv, runErr)
	}
	if runErr != nil {
		return inv.fail(internal(errors.New("internal error: command returned both an error and a WaitFunc")))
	}

	if st.background {
		// Snapshot the arguments: diagnostics taken at join time must not
		// reflect handler mutations made between start and join.
		inv.Args = append(make([]string, 0, len(inv.Args)), inv.Args...)
		s.background = append(s.background, backgroundCmd{inv: inv, wait: wait})
		// Clear stdout and stderr, since they no longer correspond to the last
		// command executed.
		s.stdout = ""
		s.stderr = ""
		return nil
	}

	stdout, stderr, waitErr := wait(s)
	s.stdout = stdout
	s.stderr = stderr
	if stdout != "" {
		s.Logf("[stdout]\n%s", stdout)
	}
	if stderr != "" {
		s.Logf("[stderr]\n%s", stderr)
	}
	if cmdErr := evaluate(inv, waitErr); cmdErr != nil {
		return cmdErr
	}
	if waitErr != nil {
		// waitErr was expected (by st.want), so log it instead of returning it.
		s.Logf("[%v]\n", waitErr)
	}
	return nil
}

// fail reports a command-level failure, framed with the invocation's location
// and expanded arguments.
func (inv *Invocation) fail(err error) *CommandError {
	return cmdError(inv, err)
}

// locate adds the statement's source location to an error produced outside a
// command frame, such as a condition evaluation error. Statements parsed from
// a script always have a location; statements built programmatically may not.
func (st *stmt) locate(err error) error {
	if st.file == "" {
		return err
	}
	return fmt.Errorf("%s:%d: %w", st.file, st.line, err)
}
