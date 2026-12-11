// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package script

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// errCanceledByRequest is the cancellation cause recorded when an operation
// is canceled by an explicit cancel request: such a cancellation was asked
// for by the script, so it is not a failure.
var errCanceledByRequest = errors.New("canceled by request")

// errScopeClosing is the cancellation cause recorded when an operation is
// canceled because its owner scope is being disposed: the operation was
// still working when its scope closed, which is a failure to report.
var errScopeClosing = errors.New("scope is closing")

// defaultShutdownBound bounds the join phase of a scope teardown.
const defaultShutdownBound = 5 * time.Second

// validOperationName reports whether name can be carried by the trailing
// &name marker: letters, digits, underscores and hyphens, not starting with
// a digit. Other trailing &-tokens remain ordinary arguments, so reserving
// the marker does not affect scripts that pass such arguments literally.
func validOperationName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_' || r == '-':
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// An Operation is a unit of asynchronous work started by a background
// command: it has an identity within its owning scope, a context that
// outlives the initiating invocation, cooperative cancellation, and a
// repeatable result.
//
// Cancellation is a request, not completion: Cancel asks the operation to
// stop, and the operation's task observes its context and returns. The
// engine cannot terminate a goroutine, so an operation that ignores its
// context keeps running — its owner scope's teardown reports it as stuck,
// refuses to complete, and leaves the scope's resources undisposed rather
// than pulling them out from under live work.
//
// An Operation must be used on the goroutine that is executing the script.
type Operation struct {
	name  string
	inv   *Invocation
	scope *Scope

	ctx    context.Context
	cancel context.CancelCauseFunc

	done chan struct{}

	// completed by the operation goroutine when the task returns
	stdout, stderr string
	err            error

	// collected marks that the operation's result has been consumed and its
	// name released.
	collected bool

	// stopWatch stops the scope-lineage watcher once the operation is
	// complete.
	stopWatch func() bool

	// want is the expectation the outcome is evaluated under: the one that
	// accompanied the background intent, which a delegating chain carries
	// from the statement that requested the work.
	want expectedStatus
}

// Name returns the operation's name, or the empty string for an anonymous
// operation.
func (op *Operation) Name() string { return op.name }

// Context returns the context governing the operation: it is canceled by an
// explicit cancel request, by the disposal of the operation's owning scope,
// by cancellation of the state's base context (the owner scope's lineage),
// by its deadline, and when the operation completes. It carries the values
// and the effective deadline of the invocation that started the operation.
func (op *Operation) Context() context.Context { return op.ctx }

// Cancel asks the operation to stop. Cancel is idempotent: the first call
// records the cause and cancels the operation context; later calls, and
// calls on a completed operation, do nothing and never change an outcome the
// operation has already recorded.
func (op *Operation) Cancel() {
	select {
	case <-op.done:
		// A completed outcome is never reclassified after the fact.
		return
	default:
		op.cancel(errCanceledByRequest)
	}
}

// Done returns a channel that is closed when the operation completes.
func (op *Operation) Done() <-chan struct{} { return op.done }

// Canceled reports whether the operation was canceled by an explicit cancel
// request. A cancellation by scope disposal or by a deadline is not a
// cancellation by request; the cause is read from the operation context, so
// later calls can never reclassify a completed operation.
func (op *Operation) Canceled() bool {
	return context.Cause(op.ctx) == errCanceledByRequest
}

// Wait blocks until the operation completes and returns its result. Wait is
// repeatable and has no side effects: it does not route output and does not
// release the operation's name. The result's error is nil for an operation
// canceled by an explicit request, and carries any other failure the
// operation reported.
func (op *Operation) Wait() Result {
	<-op.done
	return Result{Stdout: op.stdout, Stderr: op.stderr, Err: op.resultErr()}
}

// collect waits for the operation to complete and releases its name: the
// one-time collection the engine's collection paths share.
func (op *Operation) collect() Result {
	res := op.Wait()
	op.collected = true
	if op.scope != nil && op.name != "" {
		if cur, ok := op.scope.byName[op.name]; ok && cur == op {
			delete(op.scope.byName, op.name)
		}
	}
	return res
}

// Collect waits for the operation to complete, releases its name, and
// returns the outcome evaluated under the operation's recorded expectation:
// nil when the expectation absorbed it, the framed failure otherwise. A
// handler that discards that error conceals the check, as with any command
// error. Collection is one-time: a later wait command reports the operation
// as unknown.
func (op *Operation) Collect() Result {
	res := op.collect()
	res.Err = evaluateWant(op.want, op.inv, res.Err)
	return res
}

// displayName returns the name for diagnostics, with a placeholder for
// anonymous operations.
func (op *Operation) displayName() string {
	if op.name == "" {
		return "<anonymous>"
	}
	return op.name
}

// resultErr is the operation's classified outcome: an explicit cancellation
// request is not a failure; any other cancellation — scope disposal, a
// deadline, the enclosing state — is a failure named by its cause; and any
// independent error the operation reported stands on its own.
func (op *Operation) resultErr() error {
	if op.err == nil {
		return nil
	}
	if !errors.Is(op.err, context.Canceled) {
		return op.err
	}
	switch cause := context.Cause(op.ctx); cause {
	case nil, context.Canceled:
		// The operation ended on its own: a nil result stays nil, and a
		// self-reported context.Canceled stands without a cause attribution.
		return op.err
	case errCanceledByRequest:
		return nil
	default:
		if op.name == "" {
			// Anonymous operations keep the plain cancellation error,
			// matching the aggregate wait's long-standing diagnostics.
			return op.err
		}
		return fmt.Errorf("operation %q was canceled by %v: %w", op.name, cause, op.err)
	}
}

// start runs the operation's task in a goroutine. When the task returns the
// operation is complete: its context is canceled and its result is
// published.
func (op *Operation) start(task Task) {
	go func() {
		defer func() {
			// A panicking task is a programming defect, not an operation
			// failure: the engine recovers it — one panic cannot take down
			// the process or leave waiters blocked — and completes the
			// operation with an engine-classified failure carrying the
			// panic value and stack, which no expectation absorbs.
			if r := recover(); r != nil {
				op.stdout, op.stderr, op.err = "", "", internal(fmt.Errorf("operation panicked: %v\n%s", r, debug.Stack()))
			}
			op.cancel(context.Canceled)
			if op.stopWatch != nil {
				op.stopWatch()
			}
			close(op.done)
		}()
		op.stdout, op.stderr, op.err = task(op.ctx)
	}()
}

// claimOperation validates name against the operations already registered in
// the scope chain — a name held by an operation that has not been collected
// yet is a collision, reported before the command runs — and returns the
// operation under construction, with its context carrying the invocation's
// context values and effective deadline under owner-controlled cancellation.
func (s *Scope) claimOperation(name string, inv *Invocation) (*Operation, error) {
	if err := s.live(); err != nil {
		// A stale retained invocation must not register work into a scope
		// that is closing or disposed: the disposal would neither cancel
		// nor report it.
		return nil, internal(err)
	}
	if name != "" {
		// A background block header's claim travels with its body: claiming
		// a claimed name collides, unless this invocation is itself a
		// delegated forward of the innermost claim, in which case the claim
		// transfers — the nested registration replaces it. Collected
		// operations no longer hold their names. A name held by an
		// unfinished operation anywhere in the scope chain is a collision
		// too.
		for i, claimed := range inv.claimed {
			if claimed.collected || claimed.name != name {
				continue
			}
			if inv.delegating == nil || i != len(inv.claimed)-1 {
				return nil, internal(fmt.Errorf("operation name %q is already claimed by the enclosing block header", name))
			}
			inv.claimed = append(inv.claimed[:i], inv.claimed[i+1:]...)
			break
		}
		if s.lookupOperation(name) != nil {
			return nil, internal(fmt.Errorf("operation name %q is already used by an unfinished operation", name))
		}
	}
	op := &Operation{
		name:  name,
		inv:   inv,
		scope: s,
		done:  make(chan struct{}),
	}
	values := context.WithoutCancel(inv.ctx)
	var releaseDeadline context.CancelFunc
	if d, ok := inv.ctx.Deadline(); ok {
		values, releaseDeadline = context.WithDeadline(values, d)
	}
	causeCtx, cancelCause := context.WithCancelCause(values)
	op.cancel = func(cause error) {
		if releaseDeadline != nil {
			releaseDeadline()
		}
		cancelCause(cause)
	}
	op.ctx = causeCtx
	// The outcome is evaluated under the expectation that accompanied the
	// background intent: a delegating chain carries it from the statement
	// that requested the work, so a nested registration cannot conceal a
	// failure behind its own (expectation-less) statement.
	op.want = inv.intentWant
	if op.want == "" {
		op.want = inv.stmt.want
	}
	return op, nil
}

// register publishes the operation in the scope: it becomes visible to
// lookups and to the scope's teardown, and it starts watching the scope's
// lineage, so cancellation of the state's base context or of an enclosing
// scope reaches the running operation with its cause — independently of the
// disposal walk, which records its own cause once begun, either in this
// scope or at the state's teardown.
func (s *Scope) register(op *Operation) {
	s.ops = append(s.ops, op)
	if s.lineage != nil {
		// Watch the scope's cancellation lineage: cancellation of the
		// state's base context or of an enclosing scope reaches the running
		// operation with its cause. The watcher stops when the operation
		// completes, so live operations bound the cost.
		stop := context.AfterFunc(s.lineage, func() {
			op.cancel(context.Cause(s.lineage))
		})
		op.stopWatch = stop
	}
	if op.name != "" {
		if s.byName == nil {
			s.byName = make(map[string]*Operation)
		}
		s.byName[op.name] = op
	}
}

// release discards an operation that produced no work: its context is
// canceled, and its name claim — never having been registered — vanishes
// with it. Nested operations are unaffected:
// their contexts were cut from this one at creation.
func (op *Operation) release() {
	op.cancel(context.Canceled)
}

// lookupOperation resolves name through the scope chain, innermost first.
func (s *Scope) lookupOperation(name string) *Operation {
	if name == "" {
		return nil
	}
	for cur := s; cur != nil; cur = cur.parent {
		if op, ok := cur.byName[name]; ok {
			return op
		}
	}
	return nil
}

// pendingOps returns the scope's operations that have not been collected
// yet, in start order.
func (s *Scope) pendingOps() []*Operation {
	var out []*Operation
	for _, op := range s.ops {
		if !op.collected {
			out = append(out, op)
		}
	}
	return out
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
				// The wait was interrupted: the operation is not collected,
				// its name is not released, and it keeps running.
				evalErrs = joinErr(evalErrs, internal(fmt.Errorf("wait for operation %s was interrupted: %w",
					strconv.Quote(op.displayName()), inv.ctx.Err())))
				interrupted = true
				return
			}
		}
		stdout, stderr, evalErr := inv.collectOperation(op)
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
			join(op)
		}
	} else {
		for _, name := range names {
			op := scope.lookupOperation(name)
			if op == nil {
				evalErrs = joinErr(evalErrs, internal(fmt.Errorf("unknown operation %q", name)))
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
func (inv *Invocation) collectOperation(op *Operation) (stdout, stderr string, evalErr error) {
	res := op.collect()
	s := inv.State
	beforeArgs := ""
	if len(op.inv.Args) > 0 {
		beforeArgs = " "
	}
	// The operation header is engine diagnostics: it stays in the log even
	// when the surrounding execution captures command output.
	s.Logf("[background] %s%s%s\n", op.inv.stmt.name, beforeArgs, quoteArgs(op.inv.Args))
	if inv.sink != nil && !inv.sink.closed {
		// A capture opened by an enclosing invocation holds the operation's
		// output while that execution is live; the state's buffers are not
		// touched. Once the capturing invocation has returned, the sink is
		// dead and the output routes to the state instead.
		inv.sink.stdout.WriteString(res.Stdout)
		inv.sink.stderr.WriteString(res.Stderr)
		return "", "", evaluateWant(op.want, op.inv, res.Err)
	}
	if res.Stdout != "" {
		s.Logf("[stdout]\n%s", res.Stdout)
		stdout = res.Stdout
	}
	if res.Stderr != "" {
		s.Logf("[stderr]\n%s", res.Stderr)
		stderr = res.Stderr
	}
	if res.Err != nil {
		s.Logf("[%v]\n", res.Err)
	}
	if op.Canceled() && res.Err == nil {
		// the cancellation the script asked for happened: visible, benign
		s.Logf("[%v]\n", context.Cause(op.ctx))
	}
	return stdout, stderr, evaluateWant(op.want, op.inv, res.Err)
}

// shutdownDeadline returns the deadline bounding one teardown cascade: the
// scope's owned operations and the stuck child scopes its disposal drains
// share the same bound. Each scope disposal begins its own cascade. Zero
// means the default of five seconds.
func (s *State) shutdownDeadline() time.Time {
	bound := defaultShutdownBound
	if s.ShutdownTimeout > 0 {
		bound = s.ShutdownTimeout
	}
	return time.Now().Add(bound)
}
