// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package script

import (
	"context"
	"errors"
	"fmt"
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

	// cancelCause records why the operation was canceled: nil until a
	// cancellation request or scope disposal canceled it. Once set it never
	// changes, so a cancellation cannot retroactively reclassify a completed
	// operation.
	cancelCause error

	// collected marks that the operation's result has been consumed and its
	// name released.
	collected bool
}

// Name returns the operation's name, or the empty string for an anonymous
// operation.
func (op *Operation) Name() string { return op.name }

// Context returns the context governing the operation: it is canceled by an
// explicit cancel request, by the disposal of the operation's owning scope,
// by its deadline, and when the operation completes. It carries the values
// and the effective deadline of the invocation that started the operation.
func (op *Operation) Context() context.Context { return op.ctx }

// Cancel asks the operation to stop. Cancel is idempotent: the first call
// records the cause and cancels the operation context; later calls, and
// calls on a completed operation, do nothing and never change an outcome the
// operation has already recorded.
func (op *Operation) Cancel() {
	if op.cancelCause == nil {
		op.cancelCause = errCanceledByRequest
		op.cancel(errCanceledByRequest)
	}
}

// Done returns a channel that is closed when the operation completes.
func (op *Operation) Done() <-chan struct{} { return op.done }

// Canceled reports whether the operation was canceled by an explicit cancel
// request. A cancellation by scope disposal or by a deadline is not a
// cancellation by request.
func (op *Operation) Canceled() bool {
	return op.cancelCause == errCanceledByRequest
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

// Collect waits for the operation to complete, routes its output to the
// state, releases its name, and returns its result. Collection is one-time:
// a later wait command reports the operation as unknown.
func (op *Operation) Collect() Result {
	res := op.Wait()
	op.collected = true
	if op.scope != nil && op.name != "" {
		if cur, ok := op.scope.byName[op.name]; ok && cur == op {
			delete(op.scope.byName, op.name)
		}
	}
	return res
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
	if op.cancelCause == errCanceledByRequest {
		return nil
	}
	if op.name == "" {
		// Anonymous operations keep the plain cancellation error, matching
		// the aggregate wait's long-standing diagnostics.
		return op.err
	}
	cause := context.Cause(op.ctx)
	if cause == nil || errors.Is(cause, context.Canceled) {
		return op.err
	}
	return fmt.Errorf("operation %q was canceled by %v: %w", op.name, cause, op.err)
}

// start runs the operation's task in a goroutine. When the task returns the
// operation is complete: its context is canceled and its result is
// published.
func (op *Operation) start(task Task) {
	go func() {
		op.stdout, op.stderr, op.err = task(op.ctx)
		// Publishing completion cancels the operation context, releasing it;
		// the recorded cause never changes once set.
		op.cancel(context.Canceled)
		close(op.done)
	}()
}

// claimOperation validates name against the operations already registered in
// the scope chain — a name held by an operation that has not been collected
// yet is a collision, reported before the command runs — and returns the
// operation under construction, with its context carrying the invocation's
// context values and effective deadline under owner-controlled cancellation.
func (s *Scope) claimOperation(name string, inv *Invocation) (*Operation, error) {
	if name != "" {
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
	return op, nil
}

// register publishes the operation in the scope: it becomes visible to
// lookups and to the scope's teardown.
func (s *Scope) register(op *Operation) {
	s.ops = append(s.ops, op)
	if op.name != "" {
		if s.byName == nil {
			s.byName = make(map[string]*Operation)
		}
		s.byName[op.name] = op
	}
}

// release discards an operation that produced no work: its name claim is
// dropped and its context is canceled. Nested operations are unaffected:
// their contexts were cut from this one at creation.
func (op *Operation) release() {
	op.cancel(context.Canceled)
	if op.scope != nil && op.name != "" {
		if cur, ok := op.scope.byName[op.name]; ok && cur == op {
			delete(op.scope.byName, op.name)
		}
	}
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

	var stdouts, stderrs []string
	var evalErrs error
	join := func(op *Operation) {
		stdout, stderr, evalErr := inv.collectOperation(op)
		if stdout != "" {
			stdouts = append(stdouts, stdout)
		}
		if stderr != "" {
			stderrs = append(stderrs, stderr)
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

	// The buffers hold the collected operations' output, exactly as the old
	// aggregate wait did.
	s.stdout = strings.Join(stdouts, "")
	s.stderr = strings.Join(stderrs, "")
	if evalErrs != nil {
		return internal(evalErrs)
	}
	return nil
}

// collectOperation waits for one operation, routes its output to the state's
// buffers and log, evaluates its outcome under the operation's own recorded
// expectation, and releases its name.
func (inv *Invocation) collectOperation(op *Operation) (stdout, stderr string, evalErr error) {
	res := op.Collect()
	s := inv.State
	beforeArgs := ""
	if len(op.inv.Args) > 0 {
		beforeArgs = " "
	}
	s.Logf("[background] %s%s%s\n", op.inv.stmt.name, beforeArgs, quoteArgs(op.inv.Args))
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
	if op.cancelCause == errCanceledByRequest && res.Err == nil {
		// the cancellation the script asked for happened: visible, benign
		s.Logf("[%v]\n", context.Cause(op.ctx))
	}
	return stdout, stderr, evaluate(op.inv, res.Err)
}

// The shutdown bound of a state bounds the join phase of a scope teardown:
// how long owned operations have to stop after cancellation before teardown
// reports them stuck. Zero means the default of five seconds.
func (s *State) shutdownBound() time.Duration {
	if s.ShutdownTimeout > 0 {
		return s.ShutdownTimeout
	}
	return defaultShutdownBound
}
