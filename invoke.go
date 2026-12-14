package testscript

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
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
	// ctx is the context governing this invocation: the state's base
	// context, or a context derived from it for this invocation.
	ctx context.Context

	// State is the state of the script in which the command runs.
	State *State

	// engine is the engine whose command registry resolved the statement.
	engine *Engine

	// stmt is the statement this invocation executes. Statements parsed from
	// a script carry a source location; statements built programmatically
	// may not.
	stmt *stmt

	// scope is the scope the invocation runs in, or nil when it resolves
	// directly against the engine-level registry.
	scope *Scope

	// block is the block supplied to the command, or nil.
	block *Block

	// sink is the capture the invocation's output flows into, or nil when
	// output is routed to the state's buffers and log.
	sink *outputSink

	// operation is the operation this background statement reserved, when
	// the statement carries a & marker and a nested call has been made. A
	// Forward from this statement continues it; foreground statements hold
	// none and start independent operations through Start.
	operation     *Operation
	OperationName string

	// Args holds the command's arguments, with variables expanded.
	Args []string

	// Raw holds the command's arguments as written, unexpanded. Handlers that
	// forward arguments to other commands pass Raw values on, so that the
	// receiving command's own expansion rules apply.
	Raw []Arg

	// Background reports that the statement this invocation executes asked
	// for background execution, and OperationName holds the operation name
	// its trailing &name marker carried, if any.
	Background bool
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

	// Name is the name the command is registered under.
	Name string

	// Args are the command's arguments, unexpanded.
	Args []Arg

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
	// Err is the classified outcome: nil on success, otherwise the error as a
	// script statement would have produced it, framed with the nested
	// statement's location.
	Err error

	// Stdout and Stderr hold the nested command's output as its task
	// reported it. They are populated for every invocation; with
	// [Call.CaptureOutput] they are the only copy.
	Stdout string
	Stderr string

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

// Expand expands parsed arguments against the invocation's current
// environment, exactly as the dispatcher would expand a statement's
// arguments: quoted fragments stay literal, unquoted fragments expand, and
// each argument keeps its boundaries — expansion introduces no word
// splitting, no recursive expansion, and no reinterpretation of the
// resulting strings.
//
// Expansion has no side effects: it executes no command, evaluates no
// condition or expectation, and touches no interpreter state or captured
// output. A structural command that inspects parsed declarations decides
// itself when expansion happens, so one parsed block can be interpreted
// repeatedly against different live values.
func (inv *Invocation) Expand(args []Arg) ([]string, error) {
	if inv == nil || inv.State == nil {
		return nil, internal(errors.New("no state configured"))
	}
	return expandArgs(inv.State, args, nil), nil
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
	res := inv.engine.dispatch(inv.State, inv.nestedStmt(call, background, opName), f)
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
func (inv *Invocation) nestedStmt(call Call, background bool, opName string) *stmt {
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

// fail reports a command-level failure, framed with the invocation's location
// and expanded arguments.
func (inv *Invocation) fail(err error) *CommandError {
	return cmdError(inv, err)
}

// Publish makes value available to consumers that resolve this statement's
// operation — through [Invocation.ResolveRef], [Invocation.Operation], or
// [Operation.Resource]. It must be called from a background statement's
// handler while the operation is still reserved: publication is synchronous
// with initiation, so the next statement observes the value before the
// background task runs. Publication is once per operation; the value stays
// available until the operation completes or its reservation is released or
// discarded.
//
// The producing command owns the value's cleanup — the engine never closes
// published values. Register the release with [Invocation.OnCleanup]: the
// engine runs it exactly once at the operation's end, including when
// initiation fails. A failed initiation leaves nothing published: the value
// is cleared with the reservation. An independent nested execution has no
// reservation of its own and cannot publish.
func (inv *Invocation) Publish(value any) error {
	if value == nil {
		return internal(errors.New("Publish: nil value"))
	}
	if inv.operation == nil {
		return internal(errors.New("no background reservation to publish into"))
	}
	return inv.operation.publish(value)
}

// OnCleanup registers fn to run when this statement's operation ends: on
// completion, on release, or on discard — in every case after the
// operation's context has been canceled and synchronously before the
// operation is observed as complete. Cleanups run in reverse registration
// order on the goroutine that ends the operation; they must not touch
// interpreter state. A cleanup that returns an error or panics is recorded
// as the operation's cleanup failure — engine-classified, so no expectation
// can absorb it — without preventing the remaining cleanups. OnCleanup
// errors when the invocation has no pending reservation. It is the
// operation-owned counterpart of [Scope.OnCleanup], with the same hook
// shape.
func (inv *Invocation) OnCleanup(fn func(context.Context) error) error {
	if fn == nil {
		return internal(errors.New("OnCleanup: nil cleanup"))
	}
	if inv.operation == nil {
		return internal(errors.New("no background reservation to clean up"))
	}
	op := inv.operation
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.state != opReserved {
		return internal(fmt.Errorf("operation %s is no longer pending", op.displayName()))
	}
	op.cleanups = append(op.cleanups, fn)
	return nil
}

// waitOperations joins background operations: with no names, every
// uncollected operation of the invocation's scope in start order; with
// names, exactly those operations, resolved through the scope chain. Each
// operation's output is routed to the state and its outcome is evaluated
// under the operation's own recorded expectation — a waiting command cannot
// conceal a failed operation behind its own expectation. The returned error
// is engine-classified and terminal.
func (inv *Invocation) waitOperations(names []string) error {
	scope := inv.scope
	if scope == nil {
		scope = inv.State.root
	}
	s := inv.State
	// A live capture holds the collected output; a closed one — the
	// capturing invocation has returned, or a stale retained invocation
	// collected after it — routes to the state like no capture at all.
	route := inv.sink == nil || inv.sink.closed

	var stdouts, stderrs []string
	var evalErrs error
	interrupted := false
	join := func(op *Operation) {
		if interrupted {
			// The wait was interrupted: the remaining operations stay
			// untouched for a later wait or collection.
			return
		}
		// Completion wins over interruption: when the operation is already
		// done and the context is spent, the select may pick either branch,
		// so the context branch re-checks for completion.
		select {
		case <-op.done:
		case <-inv.ctx.Done():
			select {
			case <-op.done:
			default:
				evalErrs = joinErr(evalErrs, internal(fmt.Errorf("wait for operation %s was interrupted: %w",
					strconv.Quote(op.displayName()), inv.ctx.Err())))
				interrupted = true
				return
			}
		}
		stdout, stderr, evalErr := inv.collectOperation(op, inv.ctx)
		if route {
			if stdout != "" {
				stdouts = append(stdouts, stdout)
			}
			if stderr != "" {
				stderrs = append(stderrs, stderr)
			}
		}
		evalErrs = joinErr(evalErrs, evalErr)
	}

	if len(names) == 0 {
		for _, op := range scope.pendingOps() {
			if op.pending() {
				// Reserved: not started, so there is no outcome to join; its
				// statement still owns the initiation.
				continue
			}
			join(op)
		}
	} else {
		for _, name := range names {
			op := scope.lookupOperation(name)
			if op == nil {
				evalErrs = joinErr(evalErrs, internal(fmt.Errorf("unknown operation %q", name)))
				continue
			}
			if op.pending() {
				evalErrs = joinErr(
					evalErrs,
					internal(
						fmt.Errorf("wait for operation %s: it has not been started", strconv.Quote(op.displayName())),
					),
				)
				continue
			}
			join(op)
		}
	}

	// Outside a capture the buffers hold the collected operations' output,
	// exactly as the old aggregate wait did.
	if route {
		s.stdout = strings.Join(stdouts, "")
		s.stderr = strings.Join(stderrs, "")
	}
	if evalErrs != nil {
		return internal(evalErrs)
	}
	return nil
}

// collectOperation waits for one operation, routes its output to the state's
// buffers and log — or to the inherited capture while that capture is still
// live — evaluates its outcome under the operation's own recorded
// expectation, and releases its name.
func (inv *Invocation) collectOperation(op *Operation, waitCtx context.Context) (stdout, stderr string, evalErr error) {
	res, collectErr := op.collect(waitCtx)
	s := inv.State
	if collectErr != nil {
		// The wait was interrupted: the operation is neither collected nor
		// released; the error reports the wait itself.
		return "", "", collectErr
	}
	evalErr = evaluateWant(op.want, op.inv, res.Err)
	if cleanupErr := op.cleanupFailure(); cleanupErr != nil {
		evalErr = joinErr(evalErr, cleanupErr)
	}
	outcome := "pass"
	switch {
	case evalErr != nil:
		outcome = "fail"
	case op.Canceled():
		outcome = "canceled"
	case res.Err != nil && op.want == ExpectFailure:
		outcome = "expected failure"
	case res.Err != nil:
		outcome = "tolerated failure"
	}
	s.Logf("[background %s completed] %s (%s)\n", op.displayName(), outcome, op.elapsed.Round(time.Millisecond))
	if res.Err != nil {
		s.Logf("[%v]\n", res.Err)
	}
	if inv.sink != nil && !inv.sink.closed {
		// A capture opened by an enclosing invocation holds the operation's
		// output while that execution is live; the state's buffers are not
		// touched. Once the capturing invocation has returned, the sink is
		// dead and the output routes to the state instead.
		inv.sink.stdout.WriteString(res.Stdout)
		inv.sink.stderr.WriteString(res.Stderr)
		return "", "", evalErr
	}
	if res.Stdout != "" {
		s.logOutput("stdout", res.Stdout)
		stdout = res.Stdout
	}
	if res.Stderr != "" {
		s.logOutput("stderr", res.Stderr)
		stderr = res.Stderr
	}
	return stdout, stderr, evalErr
}

// InScope runs fn with a fresh child scope of the invocation's scope and
// disposes the scope when fn returns, on every path including panics.
//
// fn may bind commands, store values, and start nested invocations in the
// scope; outside the invocation of fn the scope has no effect, and state
// mutations the nested commands make are not rolled back. Cleanups registered
// with [Scope.OnCleanup] run when fn returns, on every path including
// panics. The error of fn is returned as-is; it is the caller's
// classification to keep, joined with any cleanup failures, which are
// engine-classified and therefore terminal.
func (inv *Invocation) InScope(fn func(*Scope) error) (err error) {
	if inv.engine == nil {
		return internal(errors.New("no engine configured"))
	}
	s := &Scope{
		engine: inv.engine,
		state:  inv.State,
		parent: inv.scope,
		ctx:    inv.Context(),
	}
	if s.parent != nil {
		// A child scope whose disposal fails stays in its parent's closing
		// list until it completes, so the parent's disposal drains it.
		s.parent.closingChildren = append(s.parent.closingChildren, s)
		s.lineage, s.cancelLineage = context.WithCancel(s.parent.lineage)
	} else {
		s.lineage, s.cancelLineage = context.WithCancel(inv.State.ctx)
	}
	defer func() {
		// Cleanups run on every path. Their failures join the body outcome:
		// a stop or skip next to a cleanup failure is not a pure control
		// outcome, so the execution fails instead of stopping cleanly.
		cleanupErr := s.finalize(s.state.shutdownDeadline())
		if r := recover(); r != nil {
			if cleanupErr != nil {
				inv.State.Logf("[scope] %v\n", cleanupErr)
			}
			panic(r)
		}
		err = joinErr(err, cleanupErr)
	}()
	return fn(s)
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
