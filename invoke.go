// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package testscript

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// An Invocation carries everything one execution of a command needs: the state
// it runs in, its arguments (raw and expanded), and the statement it was
// invoked as.
//
// An Invocation is created by the dispatcher for each execution, whether the
// command originated in a script statement or in a programmatic invocation.
// Handlers may retain an Invocation, and its Args and Raw slices, until the
// Task returned from the same execution has returned; they must not modify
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

	// ctx is the context governing this invocation: the state's base
	// context, or a context derived from it for this invocation.
	ctx context.Context

	// scope is the scope the invocation runs in, or nil when it resolves
	// directly against the engine-level registry.
	scope *Scope

	// Background reports that the statement this invocation executes asked
	// for background execution, and OperationName holds the operation name
	// its trailing &name marker carried, if any. A handler forwards them on
	// a nested call to compose with background execution without knowing
	// what the underlying command does.
	Background    bool
	OperationName string

	// block is the block supplied to the command, or nil.
	block *Block

	// sink is the capture the invocation's output flows into, or nil when
	// output is routed to the state's buffers and log.
	sink *outputSink

	// operation is the operation this background statement reserved, when
	// the statement carries a & marker and a nested call has been made. A
	// nested background call from this statement continues it; foreground
	// statements hold none and start independent operations.
	operation *Operation

	// delegated marks that this invocation was created by a delegated
	// forward — a nested background call from a background statement — so
	// its own background call continues the forwarded operation.
	delegated bool

	// forwardedBackground marks that this invocation forwarded a background
	// call: runBackground uses it to reject a delegating command that hid a
	// failed forward by doing nothing.
	forwardedBackground bool
	delegates           bool
}

// Block returns the block supplied to the command, or nil when the command
// was invoked without one. An absent block is distinct from a supplied but
// empty one: Block reports nil for the former, and [Block.Empty] identifies
// the latter.
func (inv *Invocation) Block() *Block {
	return inv.block
}

// Value returns the value stored under key in the invocation's scope chain.
// Invocations outside any scope report nothing.
func (inv *Invocation) Value(key any) (any, bool) {
	if inv.scope == nil {
		return nil, false
	}
	return inv.scope.Value(key)
}

// Operation returns the operation with the given name, resolving through
// the invocation's scope chain. Collected operations release their names
// and report not-found.
func (inv *Invocation) Operation(name string) (*Operation, bool) {
	op := inv.lookupOperation(name)
	if op == nil {
		return nil, false
	}
	return op, true
}

// lookupOperation resolves name through the invocation's scope chain.
func (inv *Invocation) lookupOperation(name string) *Operation {
	if inv.scope != nil {
		return inv.scope.lookupOperation(name)
	}
	if inv.State != nil && inv.State.root != nil {
		return inv.State.root.lookupOperation(name)
	}
	return nil
}

// Context returns the context governing this invocation: the state's base
// context, or the context a caller derived for it through [Call.Derive].
// Commands that honor cancellation and deadlines read the invocation's
// context, not the state's; a context derived for a nested invocation is
// canceled when that invocation completes.
func (inv *Invocation) Context() context.Context {
	if inv.ctx != nil {
		return inv.ctx
	}
	if inv.State != nil {
		return inv.State.ctx
	}
	return nil
}

// maxInvokeDepth bounds how deeply commands may invoke other commands.
// It exists to turn runaway recursion into an error instead of unbounded
// memory growth; legitimate recursion stays well below it.
const maxInvokeDepth = 100

// A Call names a command and its arguments for a nested invocation, started
// with [Invocation.Invoke].
//
// The arguments are expanded by the invoked command's own rules — including
// its RegexpArgs declaration — exactly as if they had been written on a script
// line. Pass forwarded [Invocation.Raw] fragments to preserve quoting, and
// [Literal] for arguments computed programmatically, which are never expanded.
type Call struct {
	// Name is the name the command is registered under.
	Name string

	// Background asks for the nested command to run in the background: the
	// engine registers an operation owned by the invocation's scope instead
	// of running the task inline.
	Background bool

	// OperationName names the operation started by a background call. A name
	// held by an unfinished operation anywhere in the scope chain is a
	// collision.
	OperationName string

	// Args are the command's arguments, unexpanded.
	Args []Arg

	// Block, when non-nil, supplies a block to the command: the parsed
	// statements a block-capable handler executes — zero, one, or many
	// times — under whatever context, scope, and capture the call carries.
	// With an empty Name the engine executes the statements directly; the
	// result's Stdout and Stderr carry the body's output only under
	// [Call.CaptureOutput] — a failing invocation may still carry partial
	// output. Forward an invocation's own block with [Invocation.Block].
	Block *Block

	// Derive, when non-nil, derives the context the nested invocation runs
	// under from the caller's context. Derive must return a context and a
	// cancel function derived from that parent — the engine assumes ownership
	// of the cancel function and calls it exactly once when the invocation
	// completes; Derive itself must never call it. A derivation that ignores
	// the parent detaches the nested execution from parent cancellation and
	// deadlines; that is the author's contract to keep.
	Derive func(parent context.Context) (context.Context, context.CancelFunc)

	// CaptureOutput opens a capture for the nested execution: the command's
	// stdout and stderr — and the output of every nested invocation it starts
	// — are returned in the [Result] for the caller to route, and are kept
	// out of the state's buffers and log. Engine diagnostics — output a
	// command writes to the state log, such as match reports — always go to
	// the state log and are never captured.
	CaptureOutput bool
}

// A Result reports the outcome of a nested invocation started with
// [Invocation.Invoke].
type Result struct {
	// Stdout and Stderr hold the nested command's output as its task
	// reported it. They are populated for every invocation; with
	// [Call.CaptureOutput] they are the only copy.
	Stdout string
	Stderr string

	// Err is the classified outcome: nil on success, otherwise the error as a
	// script statement would have produced it, framed with the nested
	// statement's location.
	Err error

	skipped bool
}

// Invoke runs the command named in call as a nested invocation in the same
// script state.
//
// The nested invocation runs synchronously in the calling goroutine. It
// expects success: no conditions are evaluated and no negation is applied, so
// a failing command comes back as a classified error in [Result.Err] that the
// caller can inspect, propagate, or handle. Unless [Call.CaptureOutput] is
// set, the nested command's output goes to the state's stdout and stderr
// buffers and its log, exactly as for a foreground statement, and mutations
// the invoked command makes to the state persist after Invoke returns. A
// capture opened by Invoke holds for the whole nested execution: output of
// deeper invocations is captured too, unless a deeper call opens its own
// capture.
//
// Invoke does not create isolation, ownership, or cleanup boundaries: it is a
// frame in the dispatcher, not a scope.
//
// Like every other access to the state, Invoke must run on the goroutine that
// is executing the script — from Run or a Task of one of that state's
// executions; concurrent use races on the state.
func (inv *Invocation) Invoke(call Call) Result {
	if inv.engine == nil {
		return Result{Err: internal(errors.New("no engine configured"))}
	}
	if call.Background && inv.operation != nil && !inv.delegates {
		return Result{Err: internal(errors.New("command does not declare background delegation"))}
	}
	f, err := newFrame(call, inv.Context(), inv.scope, inv.sink)
	if err != nil {
		return Result{Err: err}
	}
	if err := checkBlockCall(call); err != nil {
		if f.cancel != nil {
			f.cancel()
		}
		return Result{Err: err}
	}
	// The pending operation travels with nested invocations: a background
	// call made by a background statement continues it. A background call
	// also marks the invocation as having participated in background
	// initiation.
	f.operation = inv.operation
	f.delegated = call.Background
	if call.Background {
		inv.forwardedBackground = true
	}
	if call.Background && inv.operation != nil && inv.operation.satisfied() {
		// The statement's reserved operation has already been started, or a
		// forward has replaced it after its reservation was discarded:
		// another background call would start a second one. A pending
		// reservation is continued, and a discarded, unsatisfied one may be
		// replaced by a retry forward reserving fresh under the released
		// name.
		if f.cancel != nil {
			f.cancel()
		}
		return Result{Err: internal(errors.New("delegating command forwarded the background intent more than once"))}
	}
	st := &stmt{
		file:       inv.stmt.file,
		line:       inv.stmt.line,
		name:       call.Name,
		args:       call.Args,
		background: call.Background,
		opName:     call.OperationName,
		body:       call.Block,
	}
	if call.CaptureOutput {
		// The capture closes when this invocation returns — normally or
		// through a panic — so output collected later routes to the state.
		defer func() { f.sink.closed = true }()
	}
	res := inv.engine.dispatch(inv.State, st, f)
	if call.CaptureOutput {
		// The frame opened a fresh capture: report the whole subtree's
		// accumulated output, not just the head command's.
		res.Stdout = f.sink.stdout.String()
		res.Stderr = f.sink.stderr.String()
	}
	return res
}

// newFrame builds the dispatch frame for one nested call: it runs under
// parentCtx, resolves through scope, and applies the call's derivation and
// output mode. The derivation contract is the caller's to keep: Derive must
// return a context and a cancel function derived from parentCtx, and the
// engine assumes ownership of the cancel function, calling it exactly once
// when the invocation completes.
func newFrame(call Call, parentCtx context.Context, scope *Scope, inherited *outputSink) (*frame, error) {
	if parentCtx == nil {
		return nil, internal(errors.New("no context configured"))
	}
	f := &frame{scope: scope, ctx: parentCtx, sink: inherited}
	if call.Derive != nil {
		f.ctx, f.cancel = call.Derive(parentCtx)
		if f.ctx == nil || f.cancel == nil {
			return nil, internal(errors.New("Derive must return a context and a cancel function"))
		}
	}
	if call.CaptureOutput {
		f.sink = &outputSink{}
	}
	return f, nil
}

// frame carries the dispatch settings a caller controls for one nested
// invocation. Script statements dispatch with the zero frame, which runs
// under the state's base context.
type frame struct {
	ctx    context.Context
	cancel context.CancelFunc
	stop   func()
	scope  *Scope
	sink   *outputSink

	// operation is the pending operation a background statement reserved,
	// inherited by its nested background calls.
	operation *Operation

	// delegated marks a nested background call created by a delegating
	// forward.
	delegated bool
}

// An outputSink accumulates the output of one captured nested execution. It
// is closed when the capturing invocation returns; output collected after
// that routes to the state instead.
type outputSink struct {
	stdout, stderr strings.Builder
	closed         bool
}

// dispatch executes a single parsed statement. It is the only path by which a
// command runs: statements read from a script and programmatic invocations
// both go through it, and it owns condition evaluation, command resolution,
// argument preparation, handler invocation, output handling, and result
// evaluation.
//
// The returned Result.Err is always positioned: command failures are wrapped
// in a *CommandError carrying the statement's location (if any) and expanded
// arguments; errors from condition evaluation carry the statement's location
// when it has one.
//
// Handlers run synchronously in the calling goroutine.
func (e *Engine) dispatch(s *State, st *stmt, f *frame) Result {
	// The nesting bound lives on the state, not on the frames, so it holds
	// even when a handler invokes through a frame it retained from an
	// earlier execution. The frame is released on every path, including the
	// refusal, so a derived context is never left uncanceled.
	s.invokeDepth++
	depth := s.logDepth
	if st.name != "" && s.invokeDepth > 1 {
		s.logDepth++
	}
	defer func() {
		s.logDepth = depth
		s.invokeDepth--
		if f != nil && f.cancel != nil {
			// The derived context governs exactly this invocation: the
			// engine owns its cancel function and releases it exactly once,
			// here.
			f.cancel()
		}
	}()
	if s.invokeDepth > maxInvokeDepth {
		return Result{Err: st.locate(internal(errors.New("command invocation nested too deeply")))}
	}
	switch {
	case st.text != "":
		s.Logf("> %s\n", strings.TrimLeft(st.text, " \t"))
	case st.name != "":
		s.Logf("> %s\n", strings.TrimSpace(st.name+" "+quoteArgs(argTexts(st.args))))
	}

	ok, err := e.conditionsActive(s, st.conds)
	if err != nil {
		return Result{Err: st.locate(internal(err))}
	}
	if !ok {
		s.Logf("[condition not met]\n")
		return Result{skipped: true}
	}

	inv := &Invocation{
		State:         s,
		Raw:           cloneArgs(st.args),
		engine:        e,
		stmt:          st,
		ctx:           s.ctx,
		sink:          f.sink,
		scope:         s.root,
		Background:    st.background,
		OperationName: st.opName,
		block:         st.body,
	}
	if f != nil {
		if f.ctx != nil {
			inv.ctx = f.ctx
		}
		if f.scope != nil {
			inv.scope = f.scope
		}
		inv.delegated = f.delegated
		if st.background {
			// A delegated forward continues the operation the delegating
			// statement reserved; body statements reserve their own.
			inv.operation = f.operation
		}
	}

	if st.body != nil && st.name == "" {
		// A direct block invocation executes the body's statements instead
		// of resolving a command.
		return e.runBlock(inv, st.body)
	}

	if impl := e.resolve(st.name, inv.scope); impl != nil {
		usage := impl.Usage()
		inv.delegates = usage.Delegates
		if st.body != nil && impl.Usage().Block == "" {
			// The command's declared usage does not cover a block.
			return Result{Err: st.locate(internal(errors.New("command does not accept a block")))}
		}
		// Determine which arguments the command interprets as regular
		// expressions, then expand variables in the arguments.
		var regexpArgs []int
		if usage := impl.Usage(); usage.RegexpArgs != nil {
			regexpArgs = usage.RegexpArgs(argTexts(st.args)...)
		}
		inv.Args = expandArgs(s, st.args, regexpArgs)
		if st.background {
			if !usage.Async && !usage.Delegates {
				return Result{Err: inv.fail(internal(errors.New("command cannot be run in background")))}
			}
			return e.runBackground(inv, impl, st)
		}
		return inv.run(impl)
	}

	// Unknown command: expand the arguments anyway, so that the error names
	// them as the script wrote them, expanded.
	inv.Args = expandArgs(s, st.args, nil)
	return Result{Err: inv.fail(internal(errors.New("unknown command")))}
}

// runBlock executes the statements of a block body in sequence, through the
// dispatcher: each statement resolves its command and expands its arguments
// anew, against the block invocation's scope, context, and capture. The
// first failing statement ends the block with its classified outcome; a
// control outcome reaches the supervising handler, which propagates or
// handles it.
func (e *Engine) runBlock(inv *Invocation, body *Block) Result {
	for _, st := range body.stmts {
		frame := &frame{ctx: inv.ctx, scope: inv.scope, sink: inv.sink, operation: inv.operation}
		if res := e.dispatch(inv.State, st, frame); res.Err != nil {
			return res
		}
	}
	return Result{}
}

// run invokes the command implementation in the foreground and evaluates its
// outcome: the task runs synchronously in the calling goroutine under the
// invocation's context.
func (inv *Invocation) run(impl Cmd) Result {
	task, runErr := impl.Run(inv)
	if task == nil {
		if impl.Usage().Async && !impl.Usage().Delegates && runErr == nil {
			return Result{Err: inv.fail(internal(errors.New("internal error: async command returned no task")))}
		}
		return Result{Err: evaluateLogged(inv, runErr)}
	}
	if runErr != nil {
		return Result{Err: inv.fail(internal(errors.New("internal error: command returned both a task and an error")))}
	}

	s := inv.State
	stdout, stderr, waitErr := task(inv.ctx)
	if inv.sink != nil && !inv.sink.closed {
		// A live capture opened by this invocation or by an enclosing one
		// holds the output; engine diagnostics the command wrote to the
		// state log stay there.
		inv.sink.stdout.WriteString(stdout)
		inv.sink.stderr.WriteString(stderr)
	} else {
		s.stdout = stdout
		s.stderr = stderr
		if stdout != "" {
			s.logOutput("stdout", stdout)
		}
		if stderr != "" {
			s.logOutput("stderr", stderr)
		}
	}
	if cmdErr := evaluateLogged(inv, waitErr); cmdErr != nil {
		return Result{Stdout: stdout, Stderr: stderr, Err: cmdErr}
	}
	return Result{Stdout: stdout, Stderr: stderr}
}

// runBackground starts a background command. The statement's operation was
// reserved before the command ran — its name is already claimed in the
// scope — and one of three things happens here, all decided after the
// command's Run returns:
//
//   - the command produced a task: the reserved operation is started with
//     it, under a context derived from the initiating invocation;
//   - a delegated forward already started it: the delegating command must
//     not contribute work of its own, and the reservation is satisfied;
//   - the command failed or produced nothing: the reservation is released,
//     and a delegating command that hid the failure is rejected.
//
// Initiation is synchronous in the calling goroutine.
func (e *Engine) runBackground(inv *Invocation, impl Cmd, st *stmt) Result {
	op := inv.operation
	continueReserved := false
	if op != nil && op.pending() {
		// The statement's reserved operation is outstanding: a delegated
		// forward continues it, a body statement claiming the name
		// collides, and a renamed forward is rejected.
		if inv.delegated {
			if st.opName != "" && st.opName != op.name {
				return Result{Err: inv.fail(internal(fmt.Errorf("a delegated background call must keep the operation name %q", op.name)))}
			}
			continueReserved = true
		} else if st.opName == op.name {
			return Result{Err: inv.fail(internal(fmt.Errorf("operation name %q is already reserved by the enclosing background statement", st.opName)))}
		}
	}
	if !continueReserved {
		// A fresh reservation: no pending operation, or a released one
		// (a retry after a failed forward is legitimate), or an
		// independent operation under a different name.
		want := st.want
		if inv.delegated && op != nil {
			// A delegated forward replacing a discarded reservation carries
			// the statement's intent: it keeps the reserved name and
			// expectation, and the statement follows the replacement.
			if st.opName != op.name {
				return Result{Err: inv.fail(internal(fmt.Errorf("a delegated background call must keep the operation name %q", op.name)))}
			}
			want = op.want
		}
		reserved, err := inv.scope.reserve(st.opName, want, inv)
		if err != nil {
			return Result{Err: inv.fail(err)}
		}
		if inv.delegated && op != nil {
			// The replacement carries the intent: link it so the reserving
			// statement and the gates below see the intent as satisfied.
			op.setSuccessor(reserved)
		}
		op = reserved
		inv.operation = op
	} else {
		// Re-derive the execution context for this initiation: nested
		// derivations — a modifier's, for example — remain effective. The
		// reservation's own context is restored when this initiation ends
		// without starting the operation, so a retry or a fallback task does
		// not inherit the failed attempt's derivation, and the refinement's
		// deadline timer is released. A started initiation keeps the
		// refinement: the reservation context remains the delegating
		// handler's execution context for the rest of its statement.
		op.mu.Lock()
		prevCtx, prevCancel := op.ctx, op.cancel
		op.mu.Unlock()
		if err := op.refine(inv.ctx); err != nil {
			return Result{Err: st.locate(internal(err))}
		}
		defer func() {
			op.mu.Lock()
			if op.state != opReserved {
				// The refinement is live and carries the task: the
				// reservation context stays the delegating handler's
				// execution context. It cannot be released here — the
				// handler may still be running, and an operation can even
				// complete mid-handler through wait — but a deadline it
				// carries releases itself when it fires, like every
				// context deadline.
				op.mu.Unlock()
				return
			}
			// The forward failed: restore the reservation's context and
			// release the refinement's timer.
			refined := op.cancel
			op.ctx, op.cancel = prevCtx, prevCancel
			op.mu.Unlock()
			refined(context.Canceled)
		}()
	}
	// The command binds the operation's context: scope disposal, lineage
	// cancellation, cancel requests, and the effective deadline reach it.
	inv.ctx = op.ctx
	// A panic through Run unwinds without reaching the decision below. A
	// forwarded reservation is not released here: it belongs to the
	// reserving statement, whose runBackground releases it if the outcome
	// propagates, while a recovering handler may retry the forward or fall
	// back to its own task.
	defer func() {
		if !continueReserved && (op.pending() || op.discardedByLineage()) {
			op.release()
		}
	}()

	// A failed forward keeps the reserving statement's reservation: the
	// delegating command may retry, fall back, or propagate — propagation
	// releases it in the statement's own runBackground. Releasing here would
	// break both retry and fallback.
	releaseIfOwned := func() {
		if !continueReserved && (op.pending() || op.discardedByLineage()) {
			op.release()
		}
	}

	task, runErr := impl.Run(inv)
	if task == nil {
		if runErr != nil {
			releaseIfOwned()
			return Result{Err: evaluateLogged(inv, runErr)}
		}
		if op.satisfied() {
			// The intent is satisfied by exactly one started operation: the
			// one the forward continued, or the fresh one it reserved after
			// the handler discarded the statement's reservation.
			return Result{}
		}
		releaseIfOwned()
		if inv.forwardedBackground {
			// The nested call failed and the command hid the failure: the
			// background intent would silently do nothing.
			return Result{Err: inv.fail(internal(errors.New("the command discarded the background intent")))}
		}
		return Result{Err: inv.fail(internal(errors.New("internal error: async command returned no task")))}
	}
	if runErr != nil {
		releaseIfOwned()
		return Result{Err: evaluateLogged(inv, runErr)}
	}
	if op.satisfied() {
		// A delegated forward already started the operation, or a replacement
		// did after the reservation was discarded: the delegating command
		// must not start another. A discarded, unsatisfied reservation falls
		// through, and starting a task on it is rejected by start itself.
		return Result{Err: inv.fail(internal(errors.New("delegating command started its own operation")))}
	}
	if !impl.Usage().Async {
		releaseIfOwned()
		return Result{Err: inv.fail(internal(errors.New("command cannot be run in background")))}
	}

	// Start only against a live scope: a handler that tore the execution
	// down during Run must not leave behind an operation the disposal would
	// neither cancel nor report.
	if err := inv.scope.live(); err != nil {
		releaseIfOwned()
		return Result{Err: inv.fail(internal(err))}
	}
	if err := op.start(task); err != nil {
		return Result{Err: inv.fail(err)}
	}
	inv.State.Logf("[background %s started]\n", op.displayName())
	// Clear stdout and stderr, since they no longer correspond to the last
	// command executed.
	inv.State.stdout = ""
	inv.State.stderr = ""
	return Result{}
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
