// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package script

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

	// claimed are the operations claimed by this background statement and
	// the enclosing background block headers: claims made inside the body
	// see those names as taken.
	claimed []*Operation

	// sink is the capture the invocation's output flows into, or nil when
	// output is routed to the state's buffers and log.
	sink *outputSink

	// delegatedBackground marks that this invocation already forwarded its
	// background intent to a nested call: producing no task is then the
	// normal outcome of a delegating command, but only once the nested call
	// has registered the operation (delegatedConsumed).
	delegatedBackground bool

	// delegating is the invocation whose background intent this invocation
	// was created to forward, or nil for a statement-level invocation.
	delegating *Invocation

	// intentWant is the expectation that accompanied the forwarded intent:
	// the statement prefix of the background statement that requested the
	// work, carried down a delegation chain.
	intentWant expectedStatus

	// delegatedConsumed marks that the forwarded intent became a registered
	// operation; it propagates up a delegation chain with the acceptance.
	delegatedConsumed bool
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
	// The outstanding claims travel with nested invocations: a background
	// block header's claim is taken for its whole body, through forwarding,
	// and a delegating forward transfers it at the nested claim.
	f.claimed = inv.claimed
	if call.Background && inv.Background {
		// Forwarding a background call from this background statement is
		// delegation: producing no task is then the normal outcome of this
		// command, once the nested call registers its operation. A forward
		// after the intent was consumed would register a second operation;
		// one after a failed attempt is a legitimate retry. A foreground
		// statement carries no intent and may start several operations.
		if inv.delegatedConsumed {
			if f.cancel != nil {
				f.cancel()
			}
			return Result{Err: internal(errors.New("delegating command forwarded the background intent more than once"))}
		}
		inv.delegatedBackground = true
		f.delegating = inv
		// The expectation travels with the intent: the eventual outcome is
		// evaluated under the statement that requested the work.
		f.intentWant = inv.intentWant
		if f.intentWant == "" {
			f.intentWant = inv.stmt.want
		}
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

	// delegating is the invocation forwarding background intent through the
	// nested invocation built from this frame, or nil.
	delegating *Invocation

	// intentWant is the expectation carried with the forwarded intent.
	intentWant expectedStatus

	// claimed are the operations claimed by background block headers
	// enclosing the statements this frame executes.
	claimed []*Operation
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
	defer func() {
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

	ok, err := e.conditionsActive(s, st.conds)
	if err != nil {
		return Result{Err: st.locate(internal(err))}
	}
	if !ok {
		s.Logf("[condition not met]\n")
		return Result{}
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
		inv.delegating = f.delegating
		inv.intentWant = f.intentWant
		inv.claimed = f.claimed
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
		if st.background {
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
		if st.text != "" {
			inv.State.Logf("> %s\n", st.text)
		}
		frame := &frame{ctx: inv.ctx, scope: inv.scope, sink: inv.sink, claimed: inv.claimed}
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
		if impl.Usage().Async && runErr == nil {
			return Result{Err: inv.fail(internal(errors.New("internal error: async command returned no task")))}
		}
		return Result{Err: evaluate(inv, runErr)}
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
			s.Logf("[stdout]\n%s", stdout)
		}
		if stderr != "" {
			s.Logf("[stderr]\n%s", stderr)
		}
	}
	if cmdErr := evaluate(inv, waitErr); cmdErr != nil {
		return Result{Stdout: stdout, Stderr: stderr, Err: cmdErr}
	}
	if waitErr != nil {
		// waitErr was expected (by st.want), so log it instead of returning it.
		s.Logf("[%v]\n", waitErr)
	}
	return Result{Stdout: stdout, Stderr: stderr}
}

// runBackground starts a background command: the command's task runs in a
// goroutine under an operation context that outlives the initiating
// invocation, and the engine registers an operation owned by the
// invocation's scope. Initiation is synchronous in the calling goroutine.
func (e *Engine) runBackground(inv *Invocation, impl Cmd, st *stmt) Result {
	// The operation identity is claimed before the command runs: a name
	// collision is reported before any handler side effect.
	op, err := inv.scope.claimOperation(st.opName, inv)
	if err != nil {
		return Result{Err: inv.fail(err)}
	}
	// The operation context governs synchronous initiation: commands bind
	// the processes and resources they start to it.
	inv.ctx = op.ctx
	// The claimed name is taken for the body: a statement inside the block
	// claiming it is a collision, while a delegating forward transfers it.
	inv.claimed = append(inv.claimed, op)

	task, runErr := impl.Run(inv)
	if task == nil {
		op.release()
		if runErr != nil {
			return Result{Err: evaluate(inv, runErr)}
		}
		if inv.delegatedBackground {
			if !inv.delegatedConsumed {
				// The nested call failed and the command hid the failure:
				// the background intent would silently do nothing.
				return Result{Err: inv.fail(internal(errors.New("delegating command discarded a failed nested call")))}
			}
			// The nested call registered the operation; the intent is
			// satisfied by exactly that one operation.
			if inv.delegating != nil {
				inv.delegating.delegatedConsumed = true
			}
			return Result{}
		}
		if !impl.Usage().Async {
			return Result{Err: inv.fail(internal(errors.New("command cannot be run in background")))}
		}
		return Result{Err: inv.fail(internal(errors.New("internal error: async command returned no task")))}
	}
	if runErr != nil {
		op.release()
		return Result{Err: evaluate(inv, runErr)}
	}
	if inv.delegatedBackground && inv.delegatedConsumed {
		// A delegating command must not start an operation of its own: the
		// nested call already registered exactly one.
		op.release()
		return Result{Err: inv.fail(internal(errors.New("delegating command started its own operation")))}
	}
	if !impl.Usage().Async && !inv.delegatedBackground {
		// The command contributed work of its own but never declared itself
		// meaningful in the background.
		op.release()
		return Result{Err: inv.fail(internal(errors.New("command cannot be run in background")))}
	}

	// Register only in a live scope: a handler that tore the execution down
	// during Run must not leave behind an operation the disposal would
	// neither cancel nor report.
	if err := inv.scope.live(); err != nil {
		op.release()
		return Result{Err: inv.fail(internal(err))}
	}
	inv.scope.register(op)
	op.start(task)
	if inv.delegating != nil {
		inv.delegating.delegatedConsumed = true
	}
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
