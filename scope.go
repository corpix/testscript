// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package testscript

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A Scope holds the command bindings and programmatic values of one explicit
// region of nested execution, ahead of the engine-level registry.
//
// A scope is created and disposed explicitly — [Invocation.InScope] runs a
// function with a fresh child scope and disposes it when the function
// returns, on every path including panics. A scope is not an execution
// context and an invocation is not a scope: deriving a context never creates
// one, and a nested invocation never creates one; a scope exists only where
// the extension opens one, and nested executions govern themselves by it
// through [Call.Scope].
//
// Resolution walks the scope chain from the innermost scope to its parents
// and falls back to the engine-level registry, so a binding in a scope
// shadows the bindings of outer scopes and the engine until the scope is
// disposed. After disposal the handle is inert: operations that would have
// effects report errors, reads report nothing.
//
// Like every other access to the state, a Scope must be used on the goroutine
// that is executing the script.
type Scope struct {
	engine *Engine
	state  *State
	parent *Scope
	ctx    context.Context

	cmds   map[string]Cmd
	values map[any]any

	// lineage carries the scope's cancellation ancestry: derived from the
	// parent scope's lineage — the root's from the state's base context —
	// it is canceled when the state or an enclosing scope shuts down, and
	// at the scope's completed disposal. Every operation registered in the
	// scope watches it, so cancellation of the state's base context reaches
	// running operations independently of the disposal walk, while the
	// opening invocation's disposal does not. The lineage is unrelated to
	// the opening invocation's context: operations deliberately outlive it.
	lineage       context.Context
	cancelLineage context.CancelFunc

	cleanups []func(context.Context) error

	// cleanupsRun marks that the registered cleanups have run: a failed
	// disposal does not run them, and later teardown attempts do not
	// repeat them.
	cleanupsRun bool

	// operations started in this scope, in start order; named operations are
	// also registered in byName until they are collected
	ops    []*Operation
	byName map[string]*Operation

	// closing marks that disposal has begun: new work is rejected. A scope
	// whose operations did not stop in time stays closing until they
	// terminate and disposal is retried.
	closing  bool
	disposed bool

	// closingChildren are child scopes whose disposal failed and that stay
	// registered for the retry; each detaches itself when its disposal
	// completes.
	closingChildren []*Scope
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

// finalize attempts to close the scope: it cancels and joins the operations
// owned by the scope first, then drains closing child scopes — one bound
// shared across the cascade — and finally runs the cleanups in reverse
// order, on success, failure, cancellation, and panic alike. Each cleanup
// runs with a context that the
// execution context cannot cancel — cancellation must not make disposal
// impossible — and is recovered individually: a cleanup that returns an
// error or panics becomes an engine-classified failure, and later cleanups
// still run.
//
// If an owned operation does not stop within the bound, or a child scope is
// still closing after the drain, the scope stays closing: its cleanups are
// not run — a live operation may still be using the resources they would
// release — and finalize reports a terminal failure naming what is stuck.
// Teardown is retryable: it resumes once the operations terminate, and
// completes only when every cleanup has run.
func (s *Scope) finalize(deadline time.Time) error {
	s.closing = true

	// The scope's own operations are the closest resources: they are
	// canceled and joined first, under the full bound. One shared timer
	// bounds the whole join — a stuck operation does not consume the budget
	// of its cooperative siblings. The remainder of the bound is shared
	// with the child scopes drained afterwards.
	var opErr error
	for _, op := range s.ops {
		// A reserved operation was never initiated: its statement released
		// it, or a panicking handler left it behind — either way there is
		// no live work to cancel.
		if cleanupErr := op.cancelIfStarted(errScopeClosing); cleanupErr != nil {
			opErr = joinErr(opErr, cleanupErr)
		}
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	var stuck []string
	expired := false
	for _, op := range s.ops {
		if op.collected {
			// A handler's Collect already evaluated and returned the
			// outcome; the disposal does not re-report it.
			continue
		}
		if !expired {
			select {
			case <-op.done:
			case <-timer.C:
				expired = true
			}
		}
		if expired {
			// The bound is spent: an operation that has not stopped by now
			// is stuck; one that has is still joined.
			select {
			case <-op.done:
			default:
				stuck = append(stuck, strconv.Quote(op.displayName()))
				continue
			}
		}
		// The disposal's collection waits on the operation's completion;
		// the join's own timer bounds it.
		if _, _, evalErr := op.inv.collectOperation(op, context.Background()); evalErr != nil {
			opErr = joinErr(opErr, evalErr)
		}
		op.collected = true
	}
	if len(stuck) > 0 {
		// The scope stays closing: its cleanups are not run — the stuck
		// operations may still be using the resources they would release —
		// and the disposal is retried once they terminate. The outcomes
		// already joined are reported alongside.
		return joinErr(opErr, internal(fmt.Errorf("operation(s) %s did not stop within the shutdown bound (exceeded by %s); %d cleanup(s) were not run",
			strings.Join(stuck, ", "), time.Since(deadline), len(s.cleanups))))
	}

	// Every child in this list has begun its own disposal — scopes whose
	// bodies are still running were disposed by their own InScope before
	// Execute returned. A stuck child stays registered for the retry, and
	// its failure does not stop the drain: this scope's own operations have
	// already been asked to stop and joined.
	var childErr error
	for i := len(s.closingChildren) - 1; i >= 0; i-- {
		if err := s.closingChildren[i].finalize(deadline); err != nil {
			childErr = joinErr(childErr, err)
		}
	}
	if len(s.closingChildren) > 0 {
		// A child is still stuck: its operation may be using the resources
		// this scope's cleanups would release. Stay closing — the disposal
		// completes on a later attempt, after the child's own.
		return joinErr(opErr, childErr)
	}

	// The parent's drain loop splices this scope out of its closing list on
	// success; on a stuck failure the scope stays registered for the retry.

	// Cleanups run exactly once across the teardown's attempts: a failed
	// disposal (stuck operations) does not run them, and a later attempt
	// does not repeat ones that already ran.
	if s.cleanupsRun {
		return joinErr(opErr, childErr)
	}
	ctx := context.WithoutCancel(s.ctx)
	var cleanupErr error
	for i := len(s.cleanups) - 1; i >= 0; i-- {
		cleanupErr = joinErr(cleanupErr, runCleanup(ctx, s.cleanups[i]))
	}
	s.cleanupsRun = true
	// Completed disposal releases the lineage watchers and detaches this
	// scope from its parent's closing list. The watchers are already gated
	// on the disposal: the cause they would record belongs to the walk.
	s.cancelLineage()
	s.disposed = true
	s.detach()
	return joinErr(childErr, joinErr(opErr, cleanupErr))
}

func runCleanup(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = internal(fmt.Errorf("cleanup panicked: %v", r))
		}
	}()
	if err := fn(ctx); err != nil {
		return internal(fmt.Errorf("cleanup: %w", err))
	}
	return nil
}

func joinErr(a, b error) error {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return errors.Join(a, b)
}

func (s *Scope) live() error {
	if s.closing {
		return errors.New("scope is closing")
	}
	if s.disposed {
		return errors.New("scope is disposed")
	}
	return nil
}

// Bind makes cmd available under name within the scope, shadowing the
// bindings of parent scopes and the engine for nested invocations in this
// scope. Binding over a name already bound in this same scope is an error;
// open a nested scope to shadow.
func (s *Scope) Bind(name string, cmd Cmd) error {
	if err := s.live(); err != nil {
		return internal(err)
	}
	if cmd == nil {
		return internal(errors.New("Bind: nil command"))
	}
	if _, dup := s.cmds[name]; dup {
		return internal(errors.New("command already bound in this scope"))
	}
	if s.cmds == nil {
		s.cmds = make(map[string]Cmd)
	}
	s.cmds[name] = cmd
	return nil
}

// Lookup resolves name through the scope chain, without the engine-level
// registry.
func (s *Scope) Lookup(name string) (Cmd, bool) {
	if s.disposed {
		return nil, false
	}
	for cur := s; cur != nil; cur = cur.parent {
		if cmd, ok := cur.cmds[name]; ok {
			return cmd, true
		}
	}
	return nil, false
}

// Names returns the effective command names visible in the scope: the union
// of the scope chain and the engine-level registry, with the innermost
// binding winning.
func (s *Scope) Names() []string {
	if s.disposed {
		return nil
	}
	seen := make(map[string]bool)
	for cur := s; cur != nil; cur = cur.parent {
		for name := range cur.cmds {
			seen[name] = true
		}
	}
	for _, name := range s.engine.cmdNames() {
		seen[name] = true
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// SetValue stores value under key in the scope, shadowing the value of
// parent scopes for lookups from this scope.
func (s *Scope) SetValue(key, value any) error {
	if err := s.live(); err != nil {
		return internal(err)
	}
	if s.values == nil {
		s.values = make(map[any]any)
	}
	s.values[key] = value
	return nil
}

// Operation returns the named operation owned by this scope or one of its
// parents: the handle a wrapper uses to wait for or collect an operation
// started under this scope's boundary, through [Invocation.Start] or a
// forward selected with [Call.Scope]. Operations that were already collected
// are no longer named and are not reported.
func (s *Scope) Operation(name string) (*Operation, bool) {
	op := s.lookupOperation(name)
	return op, op != nil
}

// OnCleanup registers fn to run when the scope is disposed, after the body
// of [Invocation.InScope] has returned. Cleanups run in reverse registration
// order, each with a context that the execution context cannot cancel:
// cancellation must not make disposal impossible. A cleanup that returns an
// error or panics does not prevent the remaining cleanups from running; its
// failure is engine-classified, so no expectation can absorb it.
func (s *Scope) OnCleanup(fn func(context.Context) error) error {
	if err := s.live(); err != nil {
		return internal(err)
	}
	if fn == nil {
		return internal(errors.New("OnCleanup: nil cleanup"))
	}
	s.cleanups = append(s.cleanups, fn)
	return nil
}

// Value returns the value stored under key in the scope or one of its
// parents. Disposed scopes report nothing.
func (s *Scope) Value(key any) (any, bool) {
	if s.disposed {
		return nil, false
	}
	for cur := s; cur != nil; cur = cur.parent {
		if v, ok := cur.values[key]; ok {
			return v, true
		}
	}
	return nil, false
}

// usableBy reports whether the scope may govern a nested execution dispatched
// by an invocation of the given state: the scope must belong to that execution
// state — a handle from another script's scope chain is rejected — and it must
// be live. Selection is not restricted to descendants of the invoking
// invocation's scope: ownership and visibility follow the scope itself, while
// context and capture remain the invocation's.
func (s *Scope) usableBy(state *State) error {
	if s.state != state {
		return errors.New("scope belongs to a different execution state")
	}
	return s.live()
}

// reserve creates an operation for a background statement: the name is
// reserved in the scope immediately — a later claim of it collides before
// any handler side effect — and the operation stays reserved until its task
// is started or the reservation is released.
func (s *Scope) reserve(name string, want expectedStatus, inv *Invocation) (*Operation, error) {
	if err := s.live(); err != nil {
		// A stale retained invocation must not reserve work into a scope
		// that is closing or disposed: the disposal would neither cancel
		// nor report it.
		return nil, internal(err)
	}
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
		state: opReserved,
		want:  want,
	}
	// The reservation context carries cancellation only — scope disposal,
	// lineage, cancel requests, and discard. The executing context is
	// refined at initiation, from the invocation that starts the task.
	op.ctx, op.cancel = deriveContext(inv.ctx)
	if name != "" {
		if s.byName == nil {
			s.byName = make(map[string]*Operation)
		}
		s.byName[name] = op
	}
	s.ops = append(s.ops, op)
	if s.lineage != nil {
		// Watch the scope's cancellation lineage: cancellation of the
		// state's base context or of an enclosing scope reaches the
		// operation with its cause. The watcher stops when the operation
		// completes, so live operations bound the cost.
		lineage := s.lineage
		op.stopWatch = context.AfterFunc(lineage, func() {
			op.mu.Lock()
			var cleanups []func(context.Context) error
			var cleanupCtx context.Context
			var done func()
			switch op.state {
			case opReserved:
				// The state was canceled while the operation was still
				// reserved: wake anything blocked on the operation context
				// and discard it as an already-consumed outcome — nothing to
				// report at the disposal. The registry entry and this watch
				// are dropped by the statement's own release, which runs on
				// the executing goroutine and recognizes the discard. The
				// published value goes with the reservation.
				op.clearValueLocked()
				op.cancel(context.Canceled)
				cleanupCtx = op.ctx
				cleanups = op.takeCleanupsLocked()
				op.discarded = true
				op.state = opDone
				op.err = context.Canceled
				op.collected = true
				done = func() { close(op.done) }
			default:
				op.cancel(context.Cause(lineage))
			}
			// The cleanups belong to the discard: the default branch only
			// cancels a started operation, whose cleanups its own completion
			// path runs. The discard's cleanups run with op.mu released: a
			// cleanup may call back into its operation without deadlocking.
			// Cancellation has already initiated the context-driven part;
			// runCleanups cuts the callbacks free of it. A cleanup that
			// returns an error or panics is recorded on the operation; the
			// state is being torn down, so nothing else reports it here.
			// The completion channel closes after the cleanups, so the
			// discard is observed only once they have run.
			op.mu.Unlock()
			if done != nil {
				if cleanupErr := op.runCleanups(cleanupCtx, cleanups); cleanupErr != nil {
					op.mu.Lock()
					op.cleanupErr = joinErr(op.cleanupErr, cleanupErr)
					op.mu.Unlock()
				}
				done()
			}
		})
	}
	return op, nil
}

// detach removes this scope from its parent's closing list.
func (s *Scope) detach() {
	if s.parent == nil {
		return
	}
	for i, child := range s.parent.closingChildren {
		if child == s {
			s.parent.closingChildren = append(s.parent.closingChildren[:i], s.parent.closingChildren[i+1:]...)
			return
		}
	}
}

// resolve walks the scope chain ahead of the engine-level registry.
func (e *Engine) resolve(name string, scope *Scope) Cmd {
	for cur := scope; cur != nil; cur = cur.parent {
		if cmd, ok := cur.cmds[name]; ok {
			return cmd
		}
	}
	return e.lookupCmd(name)
}
