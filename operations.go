// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package testscript

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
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
	inv   *Invocation // the statement that reserved the operation
	scope *Scope      // the owning scope

	// mu guards the lifecycle state and outcome: the engine goroutine
	// drives transitions, while scope-lineage watchers and waiters observe
	// them from other goroutines.
	mu    sync.Mutex
	state opState

	// ctx and cancel exist once the operation is started: the context is
	// derived from the initiating invocation — its values and effective
	// deadline — cut from its cancellation.
	ctx    context.Context
	cancel func(error)

	err error

	done chan struct{} // closed when the operation completes

	// completed by the operation goroutine when the task returns
	stdout, stderr string
	startedAt      time.Time
	elapsed        time.Duration

	// collected marks that the operation's result has been consumed and its
	// name released.
	collected bool

	// successor records the operation that replaced this one after its
	// reservation was discarded: a delegated forward reserving fresh under
	// the released name, carrying the statement's intent. The reserving
	// statement and the delegation gates follow the chain to tell a
	// satisfied intent from a stranded reservation. Guarded by mu.
	successor *Operation

	// discarded marks that the lineage watcher discarded this reservation:
	// its outcome and completion channel are settled, and the statement's
	// release on the engine goroutine still owes the registry entry and the
	// lineage watch. Guarded by mu.
	discarded bool

	// stopWatch stops the scope-lineage watcher once the operation is
	// complete.
	stopWatch func() bool

	// want is the expectation the outcome is evaluated under: the one that
	// accompanied the background intent, fixed by the statement that
	// reserved the operation.
	want expectedStatus

	// value is the resource the initiating command published for consumers:
	// set synchronously during initiation, cleared when the operation ends.
	// Guarded by mu.
	value     any
	published bool

	// cleanups are the functions the producing handler registered to run
	// when the operation ends; cleanupsRun marks them as run — exactly
	// once. cleanupErr holds the failure of a cleanup that panicked: it
	// surfaces when the operation's outcome is evaluated, and no
	// expectation absorbs it. Guarded by mu.
	cleanups    []func(context.Context) error
	cleanupsRun bool
	cleanupErr  error
}

// The operation lifecycle: a background statement reserves the operation —
// the name is claimed in its scope before the command runs — a delegated
// forward or the command itself starts it, and it completes when its task
// returns or its reservation is discarded. Transitions happen under mu.
type opState int

const (
	opReserved opState = iota
	opStarted
	opDone
)

// Name returns the operation's name, or the empty string for an anonymous
// operation.
func (op *Operation) Name() string { return op.name }

// Context returns the context governing the operation once it is started:
// it is canceled by an explicit cancel request, by the disposal of the
// operation's owning scope, by cancellation of the state's base context
// (the owner scope's lineage), by its deadline, and when the operation
// completes. It carries the values and the effective deadline of the
// invocation that started the task. Context returns nil while the operation
// is still reserved — its background statement has not produced the task
// that fixes the execution context.
func (op *Operation) Context() context.Context {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.ctx
}

// Cancel asks the operation to stop. Cancel is idempotent: the first call
// records the cause and cancels the operation; later calls, and calls on a
// completed operation, do nothing and never change an outcome the operation
// has already recorded. Canceling a reserved operation discards the
// reservation and releases the name.
func (op *Operation) Cancel() {
	op.mu.Lock()
	if op.state == opReserved {
		ctx := op.ctx
		cleanups, done := op.releaseLocked()
		op.mu.Unlock()
		cleanupErr := op.runCleanups(ctx, cleanups)
		if cleanupErr != nil {
			op.mu.Lock()
			op.cleanupErr = joinErr(op.cleanupErr, cleanupErr)
			op.mu.Unlock()
		}
		done()
		return
	}
	op.mu.Unlock()
	if op.cancel != nil {
		op.cancel(errCanceledByRequest)
	}
}

// Done returns a channel that is closed when the operation completes.
func (op *Operation) Done() <-chan struct{} { return op.done }

// Canceled reports whether the operation was canceled by an explicit cancel
// request. A cancellation by scope disposal or by a deadline is not a
// cancellation by request; the cause is read when the outcome is recorded,
// so later calls can never reclassify a completed operation.
func (op *Operation) Canceled() bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.cancel == nil {
		return false
	}
	return context.Cause(op.ctx) == errCanceledByRequest
}

// Wait blocks until the operation completes or ctx is done, and returns its
// raw result. Wait is repeatable and has no side effects: it does not route
// output and does not release the operation's name. The result's error is
// nil for an operation canceled by an explicit request, and carries any
// other failure the operation reported. The returned error reports the wait
// itself — an interrupted context, or a reserved operation whose initiation
// has not happened — and never the operation's outcome.
func (op *Operation) Wait(ctx context.Context) (Result, error) {
	op.mu.Lock()
	if op.state == opReserved {
		// The operation's initiation depends on the waiting handler
		// returning; blocking here would deadlock.
		name := op.displayName()
		op.mu.Unlock()
		return Result{}, fmt.Errorf("wait for operation %s: it has not been started", name)
	}
	done := op.done
	op.mu.Unlock()

	// Completion wins over interruption: when done and ctx are both ready,
	// the select may pick either branch, so the context branch re-checks
	// for completion.
	select {
	case <-done:
	case <-ctx.Done():
		select {
		case <-done:
		default:
			return Result{}, ctx.Err()
		}
	}
	return Result{Stdout: op.stdout, Stderr: op.stderr, Err: op.resultErr()}, nil
}

// collect waits for the operation to complete — bounded by ctx — and
// releases its name: the one-time collection the engine's collection paths
// share.
func (op *Operation) collect(ctx context.Context) (Result, error) {
	res, err := op.Wait(ctx)
	if err != nil {
		return res, err
	}
	op.mu.Lock()
	op.collected = true
	if op.scope != nil && op.name != "" {
		if cur, ok := op.scope.byName[op.name]; ok && cur == op {
			delete(op.scope.byName, op.name)
		}
	}
	op.mu.Unlock()
	return res, nil
}

// Collect waits — bounded by ctx — for the operation to complete, releases
// its name, and returns the outcome evaluated under the operation's
// recorded expectation: nil when the expectation absorbed it, the framed
// failure otherwise. A handler that discards that error conceals the check,
// as with any command error. The returned error reports the wait or
// collection itself; it never carries the operation's outcome. Collection
// is one-time: a later wait command reports the operation as unknown.
func (op *Operation) Collect(ctx context.Context) (Result, error) {
	res, err := op.collect(ctx)
	if err != nil {
		return res, err
	}
	res.Err = evaluateWant(op.want, op.inv, res.Err)
	if cleanupErr := op.cleanupFailure(); cleanupErr != nil {
		res.Err = joinErr(res.Err, cleanupErr)
	}
	return res, nil
}

// cleanupFailure returns the recorded failure of the operation's registered
// cleanups, if any: it is engine-classified, so no expectation absorbs it.
func (op *Operation) cleanupFailure() error {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.cleanupErr
}

// release discards a reserved operation whose initiation failed or whose
// intent was canceled: the name leaves the registry and the operation
// completes as a benign cancellation. A started operation ignores release:
// its name and outcome are managed by its scope and its task.

// cancelIfStarted cancels a started operation with the given cause; a
// reserved operation — never initiated — is released instead.
func (op *Operation) cancelIfStarted(cause error) error {
	op.mu.Lock()
	if op.state == opReserved {
		ctx := op.ctx
		cleanups, done := op.releaseLocked()
		op.mu.Unlock()
		cleanupErr := op.runCleanups(ctx, cleanups)
		if cleanupErr != nil {
			op.mu.Lock()
			op.cleanupErr = joinErr(op.cleanupErr, cleanupErr)
			op.mu.Unlock()
		}
		done()
		return op.cleanupFailure()
	}
	if op.cancel != nil {
		op.cancel(cause)
	}
	op.mu.Unlock()
	return nil
}

func (op *Operation) release() error {
	op.mu.Lock()
	ctx := op.ctx
	cleanups, done := op.releaseLocked()
	// The lineage watcher settles a reservation's discard: it flips the
	// state under the lock but closes the completion channel only after
	// its own cleanups finish. When it won the race, wait for it — the
	// failure it recorded must be visible in the joined result below.
	watcherSettled := done == nil && op.state == opDone && op.startedAt.IsZero()
	op.mu.Unlock()
	if cleanupErr := op.runCleanups(ctx, cleanups); cleanupErr != nil {
		op.mu.Lock()
		op.cleanupErr = joinErr(op.cleanupErr, cleanupErr)
		op.mu.Unlock()
	}
	if done != nil {
		done()
	} else if watcherSettled {
		<-op.done
	}
	return op.cleanupFailure()
}

// releaseLocked ends a reserved or lineage-discarded reservation: the name
// leaves the registry, the operation completes as a benign cancellation, the
// context is canceled, and the registered cleanups are returned for the
// caller to run — synchronously, before the operation is observed as
// complete. A started operation ignores release: its name and outcome are
// managed by its scope and its task. A reservation the lineage already
// discarded is released too: its outcome is settled, but the registry entry
// and the lineage watch are still the statement's to drop.
//
// The caller holds op.mu, unlocks around runCleanups, and calls the returned
// done — which completes the operation by closing op.done, and is nil when
// the lineage watcher already closed it — before re-locking.
func (op *Operation) releaseLocked() (cleanups []func(context.Context) error, done func()) {
	if op.state != opReserved && !op.discarded {
		return nil, nil
	}
	// The lineage watcher may already have settled the outcome and
	// closed the completion channel. Both paths release the watch and name.
	discarded := op.discarded
	op.discarded = false
	op.clearValueLocked()
	if !discarded {
		op.state = opDone
		op.err = context.Canceled
		op.collected = true
		if op.cancel != nil {
			op.cancel(context.Canceled)
		}
	}
	cleanups = op.takeCleanupsLocked()
	if op.stopWatch != nil {
		op.stopWatch()
		op.stopWatch = nil
	}
	if op.scope != nil && op.name != "" {
		if cur, ok := op.scope.byName[op.name]; ok && cur == op {
			delete(op.scope.byName, op.name)
		}
	}
	if !discarded {
		done = func() { close(op.done) }
	}
	return cleanups, done
}

// start initiates the reserved operation: the task runs under a context
// derived from the initiating invocation — carrying its values and its
// effective deadline, cut from its cancellation — and bounded by the scope
// lineage. The operation must still be reserved; a delegated forward that
// reaches start after another call started the operation is a state error.
// refine re-derives the operation's context from the invocation that will
// initiate it: a delegated forward's command carries its own frame
// derivation, which must remain effective when the task starts.
func (op *Operation) refine(parent context.Context) error {
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.state != opReserved {
		return internal(errors.New("the operation has already been started"))
	}
	op.ctx, op.cancel = deriveContext(parent)
	return nil
}

// pending reports whether the operation is still reserved: its task has not
// been started and its reservation has not been released.
func (op *Operation) pending() bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.state == opReserved
}

// started reports whether the operation's task has been initiated. A
// reservation that was discarded — released, canceled, or dropped by its
// lineage — reports false, so a delegated forward can tell a started
// operation from a reservation that is no longer outstanding.
func (op *Operation) started() bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	return !op.startedAt.IsZero()
}

// publish stores the value the initiating command publishes for consumers.
// It is called while the operation is still reserved — before the task
// starts — so the next statement observes the value without waiting for the
// background goroutine. Once per operation: the value identifies this
// operation's resource.
func (op *Operation) publish(value any) error {
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.state != opReserved {
		return internal(fmt.Errorf("operation %s is no longer pending", op.displayName()))
	}
	if op.published {
		return internal(fmt.Errorf("operation %s already published a value", op.displayName()))
	}
	op.published, op.value = true, value
	return nil
}

// Resource returns the value the operation's initiating command published
// with [Invocation.Publish], and whether one is available. Publication is
// synchronous with initiation — the value is observable by the next
// statement, before the background task runs — and it is gone once the
// operation completes or its reservation is released or discarded. The
// producing command owns the value's cleanup; the engine never closes
// published values.
func (op *Operation) Resource() (any, bool) {
	op.mu.Lock()
	defer op.mu.Unlock()
	if !op.published || op.state == opDone {
		return nil, false
	}
	return op.value, true
}

// setSuccessor records next as this operation's replacement: the operation a
// delegated forward reserved fresh after this reservation was discarded,
// carrying the statement's intent.
func (op *Operation) setSuccessor(next *Operation) {
	op.mu.Lock()
	op.successor = next
	op.mu.Unlock()
}

// replacement returns the operation that replaced this one, if any.
func (op *Operation) replacement() *Operation {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.successor
}

// discardedByLineage reports whether the lineage watcher discarded this
// reservation while it was still reserved: its outcome is settled and its
// statement's release still owes the registry entry and the watch.
func (op *Operation) discardedByLineage() bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.discarded
}

// satisfied reports whether the background intent this operation carries has
// been carried out: the operation started, or a successor that a delegated
// forward reserved after this reservation was discarded did. The chain is
// walked with a bound, mirroring the dispatcher's nesting bound.
func (op *Operation) satisfied() bool {
	if op.started() {
		return true
	}
	for next, n := op.replacement(), 0; next != nil && n < maxInvokeDepth; next, n = next.replacement(), n+1 {
		if next.started() {
			return true
		}
	}
	return false
}

// start initiates the reserved operation: the task runs under the operation
// context — refined by the delegated forward that continued it, or derived
// from the reserving invocation — bounded by the scope lineage.
func (op *Operation) start(task Task) error {
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.state != opReserved {
		return internal(fmt.Errorf("operation %s was already started or discarded", op.displayName()))
	}
	op.state = opStarted
	op.startedAt = time.Now()
	go func() {
		returned := false
		defer func() {
			if r := recover(); r != nil {
				op.mu.Lock()
				op.stdout, op.stderr, op.err = "", "", internal(fmt.Errorf("operation panicked: %v\n%s", r, debug.Stack()))
				op.mu.Unlock()
			} else if !returned {
				op.err = internal(errors.New("operation exited without returning"))
			}
			op.mu.Lock()
			op.clearValueLocked()
			cleanups := op.takeCleanupsLocked()
			op.mu.Unlock()
			op.elapsed = time.Since(op.startedAt)
			// Cancellation initiates context-driven cleanup; the registered
			// cleanups run after it and complete before the operation is
			// observed as complete.
			op.cancel(context.Canceled)
			if cleanupErr := op.runCleanups(op.ctx, cleanups); cleanupErr != nil {
				op.mu.Lock()
				op.cleanupErr = joinErr(op.cleanupErr, cleanupErr)
				op.mu.Unlock()
			}
			if op.stopWatch != nil {
				op.stopWatch()
			}
			close(op.done)
		}()
		op.stdout, op.stderr, op.err = task(op.ctx)
		returned = true
	}()
	return nil
}

// deriveContext derives an operation context from a parent: the parent's
// values and effective deadline are carried, its cancellation is cut, and a
// fresh cancellation cause is returned for the operation's own lifecycle.
func deriveContext(parent context.Context) (context.Context, func(error)) {
	values := context.WithoutCancel(parent)
	var releaseDeadline context.CancelFunc
	ctx := values
	if d, ok := parent.Deadline(); ok {
		ctx, releaseDeadline = context.WithDeadlineCause(values, d, context.DeadlineExceeded)
	}
	exec, cancel := context.WithCancelCause(ctx)
	cause := func(cause error) {
		// Cancel before releasing the deadline: the other way around the
		// deadline layer cancels first and the cause degrades to
		// context.Canceled.
		cancel(cause)
		if releaseDeadline != nil {
			releaseDeadline()
		}
	}
	return exec, cause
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
	if op.ctx == nil {
		// The reservation was released before initiation: the outcome is a
		// benign cancellation.
		return context.Canceled
	}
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

// clearValueLocked drops the published value: called when the operation
// completes, when its reservation is released or discarded, and when a
// failed forward restores the reservation — the producer that published
// closed the value on its error path, so a retry's publication or a fallback
// task must not serve it. The caller holds op.mu.
func (op *Operation) clearValueLocked() {
	op.value, op.published = nil, false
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

// takeCleanupsLocked marks the registered cleanups as run and returns them:
// the caller cancels the operation context, runs them in reverse order, and
// only then completes the operation. The caller holds op.mu.
func (op *Operation) takeCleanupsLocked() []func(context.Context) error {
	if op.cleanupsRun {
		return nil
	}
	op.cleanupsRun = true
	cleanups := op.cleanups
	op.cleanups = nil
	return cleanups
}

// runCleanups runs the given cleanups in reverse order on the calling
// goroutine, with panics recovered into the returned error. The caller
// decides how the failure is reported: the goroutine ending an operation
// must not touch interpreter state, because it may not be the script
// goroutine.
// runCleanups runs the registered cleanups in reverse order with their
// context cut free of cancellation. A cleanup that returns an error or
// panics is engine-classified and joined into the returned failure; the
// remaining cleanups still run.
func (op *Operation) runCleanups(ctx context.Context, cleanups []func(context.Context) error) error {
	ctx = context.WithoutCancel(ctx)
	var err error
	for i := len(cleanups) - 1; i >= 0; i-- {
		fn := cleanups[i]
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = joinErr(err, internal(fmt.Errorf("cleanup panicked: %v", r)))
				}
			}()
			if fnErr := fn(ctx); fnErr != nil {
				err = joinErr(err, internal(fmt.Errorf("cleanup: %w", fnErr)))
			}
		}()
	}
	return err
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
				evalErrs = joinErr(evalErrs, internal(fmt.Errorf("wait for operation %s: it has not been started", strconv.Quote(op.displayName()))))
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
	case res.Err != nil && op.want == failure:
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
