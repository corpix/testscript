// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package script

import (
	"context"
	"errors"
	"fmt"
	"sort"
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

	cleanups []func(context.Context) error

	disposed bool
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
		file:   inv.stmt.file,
		line:   inv.stmt.line,
	}
	defer func() {
		cleanupErr := s.dispose()
		if r := recover(); r != nil {
			// The body panicked: the cleanups have run. Cleanup failures
			// cannot ride on a panic, so they go to the state log before the
			// panic continues.
			if cleanupErr != nil {
				inv.State.Logf("[scope] %v\n", cleanupErr)
			}
			panic(r)
		}
		if cleanupErr != nil {
			var stop stopError
			if errors.As(err, &stop) {
				// A control outcome ends the script on its own terms; the
				// joined cleanup failure would be dropped together with it,
				// so it is reported through the log instead.
				inv.State.Logf("[scope] %v\n", cleanupErr)
			} else {
				err = joinErr(err, cleanupErr)
			}
		}
	}()
	return fn(s)
}

// dispose marks the scope dead and runs the registered cleanups in reverse
// order. Each cleanup runs with a context that the execution context cannot
// cancel — cancellation must not make disposal impossible — and is recovered
// individually: a cleanup that returns an error or panics becomes an
// engine-classified failure, and later cleanups still run.
func (s *Scope) dispose() error {
	s.disposed = true
	if len(s.cleanups) == 0 {
		return nil
	}
	ctx := context.WithoutCancel(s.ctx)
	var err error
	for i := len(s.cleanups) - 1; i >= 0; i-- {
		err = joinErr(err, runCleanup(ctx, s.cleanups[i]))
	}
	return err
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
	f, err := newFrame(call, s.ctx, s)
	if err != nil {
		return Result{Err: err}
	}
	st := &stmt{
		file: s.file,
		line: s.line,
		name: call.Name,
		args: call.Args,
	}
	return s.engine.dispatch(s.state, st, f)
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
