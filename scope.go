// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package script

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
// one, and a nested [Invocation.Invoke] never creates one; a scope exists
// only where the extension opens one and dispatches through it with
// [Scope.Invoke].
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

	file string
	line int

	cmds   map[string]Cmd
	values map[any]any
	sink   *outputSink

	// origin is the invocation that opened the scope: background intent
	// delegated through [Scope.Invoke] is marked on it.
	origin *Invocation

	cleanups []func(context.Context) error

	// operations started in this scope, in start order; named operations are
	// also registered in byName until they are collected
	ops    []*Operation
	byName map[string]*Operation

	// closing marks that disposal has begun: new work is rejected. A scope
	// whose operations did not stop in time stays closing until they
	// terminate and disposal is retried.
	closing  bool
	disposed bool

	// closingChildren are scopes opened inside this one whose disposal has
	// begun but not completed: their parent drains them before its own
	// cleanups.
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
		origin: inv,
		ctx:    inv.Context(),
		sink:   inv.sink,
		file:   inv.stmt.file,
		line:   inv.stmt.line,
	}
	if s.parent != nil {
		// A child scope whose disposal fails stays in its parent's closing
		// list until it completes, so the parent's disposal drains it.
		s.parent.closingChildren = append(s.parent.closingChildren, s)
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

// finalize attempts to close the scope: it drains closing child scopes,
// cancels and joins the operations owned by the scope under one join bound,
// and then runs the cleanups in reverse order — on success, failure,
// cancellation, and panic alike. Each cleanup runs with a context that the
// execution context cannot cancel — cancellation must not make disposal
// impossible — and is recovered individually: a cleanup that returns an
// error or panics becomes an engine-classified failure, and later cleanups
// still run.
//
// If an owned operation does not stop within the bound, the scope stays
// closing: its cleanups are not run — the operation may still be using the
// resources they would release — and finalize reports a terminal failure
// naming the stuck operations. Teardown is retryable: it resumes once the
// operations terminate, and completes only when every cleanup has run.
func (s *Scope) finalize(deadline time.Time) error {
	s.closing = true

	// Children detach themselves from this list when their disposal
	// completes; a stuck child stays registered for the retry.
	for i := len(s.closingChildren) - 1; i >= 0; i-- {
		if err := s.closingChildren[i].finalize(deadline); err != nil {
			return fmt.Errorf("child scope did not close: %w", err)
		}
	}

	for _, op := range s.ops {
		op.cancel(errScopeClosing)
	}
	// One deadline bounds the whole join phase: children and this scope's
	// operations share it.
	var stuck []string
	for _, op := range s.ops {
		if op.collected {
			continue
		}
		select {
		case <-op.done:
		case <-time.After(time.Until(deadline)):
			stuck = append(stuck, strconv.Quote(op.name))
		}
	}
	if len(stuck) > 0 {
		return internal(fmt.Errorf("operation(s) %s did not stop after %s; %d cleanup(s) were not run",
			strings.Join(stuck, ", "), time.Until(deadline), len(s.cleanups)))
	}

	var opErr error
	for _, op := range s.ops {
		if op.collected {
			continue
		}
		if _, _, evalErr := op.inv.collectOperation(op); evalErr != nil {
			opErr = joinErr(opErr, evalErr)
		}
		op.collected = true
	}

	// The parent's drain loop splices this scope out of its closing list on
	// success; on a stuck failure the scope stays registered for the retry.

	ctx := context.WithoutCancel(s.ctx)
	var cleanupErr error
	for i := len(s.cleanups) - 1; i >= 0; i-- {
		cleanupErr = joinErr(cleanupErr, runCleanup(ctx, s.cleanups[i]))
	}
	s.disposed = true
	// Completed disposal detaches this scope from its parent's closing list.
	s.detach()
	return joinErr(opErr, cleanupErr)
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

// Invoke runs the command named in call as a nested invocation governed by
// the scope: resolution walks this scope and its parents before the
// engine-level registry. Everything else behaves like [Invocation.Invoke];
// a nested invocation never creates a scope of its own.
func (s *Scope) Invoke(call Call) Result {
	if err := s.live(); err != nil {
		return Result{Err: internal(err)}
	}
	f, err := newFrame(call, s.ctx, s, s.sink)
	if err != nil {
		return Result{Err: err}
	}
	if call.Background && s.origin != nil {
		// Background intent delegated through this scope belongs to the
		// opening invocation: producing no task is its normal outcome.
		s.origin.delegatedBackground = true
	}
	st := &stmt{
		file:       s.file,
		line:       s.line,
		name:       call.Name,
		args:       call.Args,
		background: call.Background,
		opName:     call.OperationName,
	}
	return s.engine.dispatch(s.state, st, f)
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
