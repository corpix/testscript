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
	// its trailing &name marker carried, if any.
	Background    bool
	OperationName string

	// block is the block supplied to the command, or nil.
	block *Block

	// sink is the capture the invocation's output flows into, or nil when
	// output is routed to the state's buffers and log.
	sink *outputSink

	// operation is the operation this background statement reserved, when
	// the statement carries a & marker and a nested call has been made. A
	// Forward from this statement continues it; foreground statements hold
	// none and start independent operations through Start.
	operation *Operation
}

// Block returns the block supplied to the command, or nil when the command
// was invoked without one. An absent block is distinct from a supplied but
// empty one: Block reports nil for the former, and [Block.Empty] identifies
// the latter.
func (inv *Invocation) Block() *Block {
	return inv.block
}

// Scope returns the scope the invocation resolves against: the root scope at
// the top level, the scope selected with [Call.Scope] for a nested
// invocation, or the scope an enclosing modifier opened. Binding commands,
// storing values, and registering cleanups through it govern exactly the
// region that scope covers; the handle is inert once the scope is disposed.
func (inv *Invocation) Scope() *Scope {
	return inv.scope
}

// Value returns the value stored under key in the invocation's scope chain.
// Invocations outside any scope report nothing.
func (inv *Invocation) Value(key any) (any, bool) {
	if inv.scope == nil {
		return nil, false
	}
	return inv.scope.Value(key)
}

// errNotRef is the rejection for an argument a handler resolved as a
// reference that is not one: star-shaped but invalid, or not star-shaped at
// all.
func errNotRef() error {
	return Usage(errors.New("not an operation reference; write *name"))
}

// ResolveRef resolves an operation reference — an argument of the form
// *name ([Arg.Ref]) — to the operation it names, through the invocation's
// scope chain. A non-reference argument is a usage error; an unknown
// reference is an engine-classified error no expectation can cover: there is
// no way to wait for, cancel, or read a resource of an operation that does
// not exist.
func (inv *Invocation) ResolveRef(arg Arg) (*Operation, error) {
	name, ok := arg.Ref()
	if !ok {
		return nil, errNotRef()
	}
	op := inv.lookupOperation(name)
	if op == nil {
		return nil, internal(fmt.Errorf("unknown operation %q", name))
	}
	return op, nil
}

// Deprecate records a deprecation warning against the invoking statement:
// the statement works, and msg names the replacement. The warning is
// rendered into the transcript once per statement — however often a block
// re-executes it — and is available to the host through [State.Warnings].
// Deprecate never fails the statement. Call it from the handler, on the
// script goroutine: it is a State write, like every other access.
func (inv *Invocation) Deprecate(msg string) {
	inv.State.deprecate(inv.stmt.file, inv.stmt.line, msg)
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
// with [Invocation.Invoke], [Invocation.Start], or [Invocation.Forward].
//
// The arguments are expanded by the invoked command's own rules — including
// its RegexpArgs declaration — exactly as if they had been written on a script
// line. Pass forwarded [Invocation.Raw] fragments to preserve quoting, and
// [Literal] for arguments computed programmatically, which are never expanded.
type Call struct {
	// Name is the name the command is registered under.
	Name string

	// Args are the command's arguments, unexpanded.
	Args []Arg

	// Scope, when non-nil, selects the execution boundary: command
	// resolution walks that scope and its parents ahead of the engine-level
	// registry, and background work started under the call is owned by that
	// scope. The scope must be live and must belong to the same execution
	// state as the invoking invocation. Context and capture are invocation
	// concerns and are inherited from the caller regardless of the
	// selection; ownership and visibility are scope concerns and follow the
	// selected scope.
	Scope *Scope

	// Block, when non-nil, supplies a block to the command: the parsed
	// statements a block-capable handler executes — zero, one, or many
	// times — under whatever context, scope, and capture the call carries.
	// With an empty Name the engine executes the statements directly; the
	// result's Stdout and Stderr carry the body's output only under
	// [Call.CaptureOutput] — a failing invocation may still carry partial
	// output. Forward an invocation's own block with [Invocation.Block] or
	// execute it with [Invocation.InvokeBlock].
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
// [Invocation.Invoke], [Invocation.Start], or [Invocation.Forward].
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

// Invoke runs the command named in call as an independent nested invocation in
// the same script state.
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
// frame in the dispatcher, not a scope. An outstanding background reservation
// does not restrict Invoke: independent synchronous execution never touches
// the calling statement's intent.
//
// Like every other access to the state, Invoke must run on the goroutine that
// is executing the script — from Run or a Task of one of that state's
// executions; concurrent use races on the state.
func (inv *Invocation) Invoke(call Call) Result {
	return inv.invoke(call, modeInvoke, "")
}

// Start initiates the command named in call as a new, independent background
// operation, exactly as a script statement with a trailing & marker would:
// the same background-capability validation and reservation satisfaction
// rules apply. The operation is owned by the selected scope ([Call.Scope], or
// the invocation's scope) and expects success.
//
// name reserves the operation's identity; a name held by an unfinished
// operation anywhere in the scope chain is a collision. The empty name starts
// an anonymous operation: no identity is claimed, and the operation
// participates in an aggregate wait.
//
// Start is unrelated to any reservation the calling statement holds: it
// neither continues nor consumes one, and it may be called while a
// reservation is pending. It returns after initiation, not completion; use
// [Invocation.Operation] and [Operation.Collect] to join the outcome.
func (inv *Invocation) Start(call Call, name string) Result {
	if name != "" && !validOperationName(name) {
		return Result{Err: internal(fmt.Errorf("Start: invalid operation name %q", name))}
	}
	return inv.invoke(call, modeStart, name)
}

// Forward delegates the calling statement's execution to the command named in
// call. It is the one spelling for both execution modes: the engine knows
// whether the statement carries a background reservation.
//
// In the foreground, Forward runs the target synchronously and returns its
// result; the handler reports it through Run, and the statement's own
// expectation is evaluated once, at the statement.
//
// In a background statement, Forward transfers the statement's reservation:
// the target command — or its own forward — initiates the operation, under
// the reserved name and expectation. A failed forward restores the
// reservation: the handler sees the classified failure in [Result.Err] and
// may retry the forward, or fall back to returning its own task. The
// reservation is satisfied at most once: a forward after satisfaction is
// rejected, while failed attempts may be retried. A handler that hides a
// forward failure and returns without
// satisfying the reservation is rejected at the statement.
//
// Any command may forward in the foreground. In a background statement,
// Forward transfers the statement's reservation and requires the calling
// command to have a Background handler.
func (inv *Invocation) Forward(call Call) Result {
	return inv.invoke(call, modeForward, "")
}

// InvokeBlock executes the invocation's own block once. It is equivalent to
// invoking Call{Block: inv.Block()} — the block runs under the invocation's
// context, scope, and capture state — with the block's presence checked
// explicitly: a command without a block is a usage error ([ErrUsage]).
//
// Blocks are immutable and may be executed any number of times: repetition
// and retry modifiers call InvokeBlock in loops and guards. Output policy and
// context derivation are Call-level choices; use Invoke with a block call for
// them.
func (inv *Invocation) InvokeBlock() Result {
	if inv.block == nil {
		return Result{Err: Usage(errors.New("command has no block"))}
	}
	return inv.invoke(Call{Block: inv.block}, modeInvoke, "")
}

// InvokeScopedBlock acquires the block's resources and executes the block: it
// runs setup in a fresh child scope of the invocation's scope and, when
// setup succeeds, executes the invocation's own block once inside that scope.
// The scope is disposed when the block has run — on every path, including
// panics and setup failures — and cleanups registered with [Scope.OnCleanup]
// run in reverse order at the disposal.
//
// A setup failure disposes the scope and is returned in [Result.Err] with the
// classification the setup gave it. Cleanup failures join the outcome and are
// engine-classified: they are terminal, and no expectation absorbs them.
//
// InvokeScopedBlock is a composition of [Invocation.InScope] and
// [Invocation.InvokeBlock]; the general primitives remain sufficient for
// arbitrary block composition.
func (inv *Invocation) InvokeScopedBlock(setup func(*Scope) error) Result {
	if inv.block == nil {
		return Result{Err: Usage(errors.New("command has no block"))}
	}
	var res Result
	err := inv.InScope(func(s *Scope) error {
		if setup != nil {
			if err := setup(s); err != nil {
				return err
			}
		}
		res = inv.invoke(Call{Scope: s, Block: inv.block}, modeInvoke, "")
		return res.Err
	})
	if err != nil {
		// The scope's disposal failures join the body outcome; they are
		// engine-classified and terminal, and the body's own outcome is
		// preserved alongside them.
		res.Err = err
	}
	return res
}

// An entryMode selects what a call through the pipeline means: an independent
// synchronous execution, an independent background initiation, or a
// delegation of the calling statement's execution.
type entryMode int

const (
	modeInvoke entryMode = iota
	modeStart
	modeForward
)

// invoke is the one authoritative nested-execution pipeline. Every public
// entry point supplies a mode and its inputs; everything else — scope
// selection and validation, context and capture inheritance, call
// validation, intent resolution, statement construction, dispatch, capture
// finalization, and result construction — happens exactly once, here.
func (inv *Invocation) invoke(call Call, mode entryMode, name string) Result {
	if inv.engine == nil {
		return Result{Err: internal(errors.New("no engine configured"))}
	}
	scope := inv.scope
	if call.Scope != nil {
		if err := call.Scope.usableBy(inv.State); err != nil {
			return Result{Err: internal(err)}
		}
		scope = call.Scope
	}
	f, err := newFrame(call, inv.Context(), scope, inv.sink)
	if err != nil {
		return Result{Err: err}
	}
	if err := inv.validateCall(call, mode); err != nil {
		f.release()
		return Result{Err: err}
	}
	background, opName := inv.intentFor(mode, name)
	if mode == modeForward && background {
		// The delegated forward continues the statement's reservation; the
		// continuation travels on the frame, not on the statement.
		f.operation = inv.operation
		f.forward = true
	}
	if call.CaptureOutput {
		// The capture closes when this invocation returns — normally or
		// through a panic — so output collected later routes to the state.
		defer func() { f.sink.closed = true }()
	}
	res := inv.engine.dispatch(inv.State, nestedStmt(inv, call, background, opName), f)
	if call.CaptureOutput {
		// The frame opened a fresh capture: report the whole subtree's
		// accumulated output, not just the head command's.
		res.Stdout = f.sink.stdout.String()
		res.Stderr = f.sink.stderr.String()
	}
	return res
}

// validateCall rejects calls the entry mode cannot express: a direct block
// execution cannot carry background intent, a background handler that
// neither returns a task nor satisfied the reservation is reported at the
// statement, and a satisfied reservation rejects further forwards.
func (inv *Invocation) validateCall(call Call, mode entryMode) error {
	switch mode {
	case modeStart:
		if call.Block != nil && call.Name == "" {
			return internal(errors.New("a block invocation cannot run in the background"))
		}
	case modeForward:
		if call.Block != nil && call.Name == "" && inv.Background {
			return internal(errors.New("a block invocation cannot run in the background"))
		}
		if inv.Background && inv.operation != nil && inv.operation.satisfied() {
			// The statement's reservation is satisfied at most once: the
			// operation it reserved — or its replacement — has been started.
			// Failed forwards do not count as satisfaction; a retry is a
			// replacement, not a second satisfaction.
			return internal(errors.New("the background intent has already been satisfied"))
		}
	}
	return nil
}

// intentFor resolves the nested statement's background mode and operation
// name for the entry: independent execution is synchronous; an independent
// initiation is always background under the given name; a delegation is
// background exactly when the calling statement carries a reservation, and
// continues it under the reserved name — a forward structurally cannot
// rename an operation.
func (inv *Invocation) intentFor(mode entryMode, name string) (background bool, opName string) {
	switch mode {
	case modeStart:
		return true, name
	case modeForward:
		if inv.Background {
			// The reserved name travels with the reservation. The read is
			// on the engine goroutine, like every other reservation-state
			// read outside the mutex.
			if inv.operation != nil {
				return true, inv.operation.name
			}
			return true, ""
		}
		return false, ""
	default:
		return false, ""
	}
}

// nestedStmt builds the statement one nested execution dispatches. Statements
// built programmatically carry the invoking statement's location; no
// expectation is copied: an independent nested execution expects success,
// and a forwarded intent keeps the reservation's recorded expectation.
func nestedStmt(inv *Invocation, call Call, background bool, opName string) *stmt {
	return &stmt{
		file:       inv.stmt.file,
		line:       inv.stmt.line,
		name:       call.Name,
		args:       call.Args,
		background: background,
		opName:     opName,
		body:       call.Block,
	}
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
			if f.cancel != nil {
				// The derivation handed over a cancel for a context the
				// engine will not use: release it rather than leak it.
				f.cancel()
			}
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
	scope  *Scope
	sink   *outputSink

	// operation is the pending reservation a background statement reserved,
	// continued by its delegated forwards.
	operation *Operation

	// forward marks a nested dispatch that continues a forwarded
	// reservation.
	forward bool
}

// release lets go of the frame's derivation: the engine owns the cancel
// function and calls it exactly once, on every path including refusals.
func (f *frame) release() {
	if f.cancel != nil {
		f.cancel()
	}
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
	if f == nil {
		// Script statements dispatch with the zero frame; every caller may
		// pass nil for it.
		f = &frame{}
	}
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
		f.release()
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
	// The frame carries the dispatch settings: the nested execution runs
	// under the frame's context and scope, and a background statement
	// continues a forwarded reservation.
	if f.ctx != nil {
		inv.ctx = f.ctx
	}
	if f.scope != nil {
		inv.scope = f.scope
	}
	if st.background {
		// A delegated forward continues the operation the delegating
		// statement reserved; body statements reserve their own.
		inv.operation = f.operation
	}

	if st.body != nil && st.name == "" {
		// A direct block invocation executes the body's statements instead
		// of resolving a command.
		return e.runBlock(inv, st.body)
	}

	if impl := e.resolve(st.name, inv.scope); impl != nil {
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
		// The available handlers declare the supported execution modes: an
		// unsupported mode is a usage error, rejected before the handler
		// runs — nothing a handler acquired can precede it.
		handler := impl.Handlers().Foreground
		if st.background {
			handler = impl.Handlers().Background
			if handler == nil {
				return Result{Err: inv.fail(Usage(errors.New("command cannot be run in background")))}
			}
			return e.runBackground(inv, handler, st, f)
		}
		if handler == nil {
			return Result{Err: inv.fail(Usage(errors.New("command cannot be run in foreground")))}
		}
		return inv.run(handler)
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
func (inv *Invocation) run(handler Handler) Result {
	task, runErr := handler(inv)
	if task == nil {
		return Result{Err: evaluateLogged(inv, runErr)}
	}
	if runErr != nil {
		// A handler that reports an error does not get its task run: the
		// underlying error is preserved for diagnostics, and the
		// classification stays terminal.
		return Result{Err: inv.fail(internal(fmt.Errorf("command returned both a task and an error: %v", runErr)))}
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

// runBackground initiates or continues a statement's background reservation,
// and one of three things happens here, all decided after the command's Run
// returns:
//
//   - the command produced a task: the reserved operation is started with
//     it, under a context derived from the initiating invocation;
//   - a delegated forward already started it: the delegating command must
//     not contribute work of its own, and the reservation is satisfied;
//   - the command failed or produced nothing: the reservation is released,
//     and a delegating command that hid the failure is rejected.
//
// The dispatch is a continuation when it comes from a delegated forward
// (frame.forward): the reserved operation is outstanding and the nested
// statement carries the reserved name. Otherwise the reservation is fresh —
// a script statement, an independent Start, or a replacement a retrying
// forward reserved under a released or lineage-discarded name. A replacement
// reserves with the original owner and links the successor, so delegation
// never moves a reservation to the dispatched scope.
//
// Initiation is synchronous in the calling goroutine.
func (e *Engine) runBackground(inv *Invocation, handler Handler, st *stmt, f *frame) Result {
	op := inv.operation
	continueReserved := f.forward && op != nil && op.pending()
	if !continueReserved {
		// A fresh reservation: no outstanding operation, or a released one
		// (a retry after a failed forward is legitimate), or an
		// independent operation under a different name.
		want := st.want
		owner := inv.scope
		if f.forward && op != nil {
			// The replacement carries the statement's intent: it keeps the
			// released reservation's name — carried by the nested statement
			// — and expectation, reserves with the original owner, and the
			// statement follows the replacement.
			want = op.want
			owner = op.scope
		}
		reserved, err := owner.reserve(st.opName, want, inv)
		if err != nil {
			return Result{Err: inv.fail(err)}
		}
		if f.forward && op != nil {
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
		prevValue, prevPublished := op.value, op.published
		prevCleanups := len(op.cleanups)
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
				//
				// A reservation that ended unstarted — lineage-discarded,
				// or canceled before initiation — was never initiated: its
				// refined context was canceled by the watcher or by the
				// cancel request, and the pre-attempt reservation context
				// is a dead end — cancel it rather than leaving a context
				// that can never be canceled again.
				if op.startedAt.IsZero() {
					prevCancel(context.Canceled)
				}
				op.mu.Unlock()
				return
			}
			// The forward failed: restore the reservation's state as it
			// was before the attempt — context, refinement timer, and
			// publication. The failed producer closed its resource on its
			// own error path, so its publication must not serve a retry or
			// a fallback; what the delegating handler published before
			// forwarding is restored untouched.
			op.clearValueLocked()
			if prevPublished {
				op.value, op.published = prevValue, true
			}
			attempt := op.cleanups[prevCleanups:]
			op.cleanups = op.cleanups[:prevCleanups]
			refined := op.cancel
			attemptCtx := op.ctx // the attempt's refined context: its values reach the attempt's cleanups
			op.ctx, op.cancel = prevCtx, prevCancel
			op.mu.Unlock()
			// Cancellation precedes the attempt's cleanups, which complete
			// before the delegating handler sees the failure.
			refined(context.Canceled)
			if cleanupErr := op.runCleanups(attemptCtx, attempt); cleanupErr != nil {
				op.mu.Lock()
				op.cleanupErr = joinErr(op.cleanupErr, cleanupErr)
				op.mu.Unlock()
			}
		}()
	}
	// The command binds the operation's context: scope disposal, lineage
	// cancellation, cancel requests, and the effective deadline reach it.
	inv.ctx = op.ctx
	// A failed forward leaves the reservation with the original statement,
	// which releases it on failure or panic. The handler can retry or fall
	// back to its own task after a failed forward.
	// Release joins the registered cleanups' failures into the returned
	// error: a cleanup that fails during initiation stays terminal, like a
	// scope cleanup failure. The release runs once: a discarded reservation
	// stays released, so a later call — the panic path's — must not release
	// again and report the recorded failure twice.
	released := false
	releaseIfOwned := func() error {
		if continueReserved || released || op.started() {
			return nil
		}
		released = true
		return op.release()
	}

	defer func() {
		// Also release on a panic through Run; the panic dominates, so the
		// cleanup failure is reported on the script log rather than joined.
		if releaseErr := releaseIfOwned(); releaseErr != nil {
			inv.State.Logf("[operation %s cleanup failed] %v\n", op.displayName(), releaseErr)
		}
	}()

	task, runErr := handler(inv)
	if task == nil {
		if runErr != nil {
			releaseErr := releaseIfOwned()
			res := Result{Err: evaluateLogged(inv, runErr)}
			if releaseErr != nil {
				res.Err = joinErr(res.Err, releaseErr)
			}
			return res
		}
		if op.satisfied() {
			// The intent is satisfied by exactly one started operation: the
			// one the forward continued, or the fresh one it reserved after
			// the handler discarded the statement's reservation. A discarded
			// reservation's own cleanup failure stays terminal: it joins the
			// statement's outcome even though the intent was satisfied.
			if releaseErr := releaseIfOwned(); releaseErr != nil {
				return Result{Err: inv.fail(releaseErr)}
			}
			return Result{}
		}
		releaseErr := releaseIfOwned()
		// The handler neither returned a task nor satisfied the reservation
		// with a forwarded operation: the background intent would silently
		// do nothing.
		err := internal(errors.New("the command discarded the background intent"))
		if releaseErr != nil {
			err = joinErr(err, releaseErr)
		}
		return Result{Err: inv.fail(err)}
	}
	if runErr != nil {
		// A handler that reports an error does not get its task initiated:
		// the underlying error is preserved for diagnostics, and the
		// classification stays terminal (D1, both modes).
		releaseErr := releaseIfOwned()
		err := internal(fmt.Errorf("command returned both a task and an error: %v", runErr))
		if releaseErr != nil {
			err = joinErr(err, releaseErr)
		}
		return Result{Err: inv.fail(err)}
	}
	if op.satisfied() {
		// A delegated forward already started the operation, or a replacement
		// did after the reservation was discarded: the delegating command
		// must not start another. A discarded, unsatisfied reservation falls
		// through, and starting a task on it is rejected by start itself.
		err := internal(errors.New("delegating command started its own operation"))
		if releaseErr := releaseIfOwned(); releaseErr != nil {
			err = joinErr(err, releaseErr)
		}
		return Result{Err: inv.fail(err)}
	}

	// Start only against a live scope: a handler that tore the execution
	// down during Run must not leave behind an operation the disposal would
	// neither cancel nor report. The owning scope is checked, not the
	// dispatched one: a forward selected a different boundary, but the
	// disposal that would cancel and report the operation is the owner's.
	if err := op.scope.live(); err != nil {
		releaseErr := releaseIfOwned()
		res := Result{Err: inv.fail(internal(err))}
		if releaseErr != nil {
			res.Err = joinErr(res.Err, releaseErr)
		}
		return res
	}
	if err := op.start(task); err != nil {
		releaseErr := releaseIfOwned()
		res := Result{Err: inv.fail(err)}
		if releaseErr != nil {
			res.Err = joinErr(res.Err, releaseErr)
		}
		return res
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
