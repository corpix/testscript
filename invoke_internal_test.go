// In-package tests for the dispatcher that need statement internals: frames
// without source locations, which no public constructor exposes.

package script

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestDispatchWithoutLocation pins that statements built programmatically may
// omit their source location: diagnostics render without one instead of
// fabricating "file:0" prefixes.
func TestDispatchWithoutLocation(t *testing.T) {
	e := testEngine()
	s, err := NewState(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}

	// A usage error from a location-less statement.
	res := e.dispatch(s, &stmt{name: "cmp", args: []Arg{Literal("onearg")}}, &frame{})
	if res.Err == nil {
		t.Fatal("expected a usage error")
	}
	if want := "cmp onearg: invalid usage"; res.Err.Error() != want {
		t.Fatalf("error = %v; want %q", res.Err, want)
	}
	if !errors.Is(res.Err, ErrUsage) {
		t.Errorf("error %v is not classified as a usage error", res.Err)
	}

	// A condition evaluation error from a location-less statement.
	res = e.dispatch(s, &stmt{name: "echo", conds: []condition{{tag: "nosuch"}}}, &frame{})
	if res.Err == nil {
		t.Fatal("expected a condition error")
	}
	if want := `unknown condition "nosuch"`; res.Err.Error() != want {
		t.Fatalf("error = %v; want %q", res.Err, want)
	}
}

// TestNestedInvocationWithoutLocation pins that a nested invocation started
// from a location-less frame stays location-less: the location is inherited,
// not fabricated.
func TestNestedInvocationWithoutLocation(t *testing.T) {
	e := testEngine()
	s, err := NewState(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}

	parent := &Invocation{
		State:  s,
		Args:   []string{"cmp", "onearg"},
		Raw:    []Arg{Literal("cmp"), Literal("onearg")},
		engine: e,
		stmt:   &stmt{name: "outer"},
		ctx:    s.ctx,
	}
	err = parent.Invoke(Call{Name: "cmp", Args: []Arg{Literal("onearg")}}).Err
	if err == nil {
		t.Fatal("expected a usage error")
	}
	if strings.Contains(err.Error(), ":0:") || strings.Contains(err.Error(), ":1:") {
		t.Fatalf("error = %v; want it to render without a fabricated location", err)
	}
	if want := "cmp onearg: invalid usage"; err.Error() != want {
		t.Fatalf("error = %v; want %q", err, want)
	}
}

// TestNestedInvocationReachesDispatcher pins that a nested invocation goes
// through the same dispatcher: an unknown command yields the same engine
// error as an unknown script command would.
func TestNestedInvocationReachesDispatcher(t *testing.T) {
	e := testEngine()
	s, err := NewState(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}

	parent := &Invocation{State: s, engine: e, stmt: &stmt{file: "script.txt", line: 3, name: "outer"}, ctx: s.ctx}
	err = parent.Invoke(Call{Name: "no-such-command"}).Err
	if err == nil {
		t.Fatal("expected an unknown-command error")
	}
	if want := `script.txt:3: no-such-command: unknown command`; err.Error() != want {
		t.Fatalf("error = %v; want %q", err, want)
	}
	var cmdErr *CommandError
	if !errors.As(err, &cmdErr) || cmdErr.Line != 3 || cmdErr.Op != "no-such-command" {
		t.Errorf("frame = %+v; want script.txt:3 no-such-command", cmdErr)
	}
}

// TestInvokeWithoutEngine pins that a frame with no engine (the bare frame
// State.CloseAndWait builds) cannot start nested invocations.
func TestInvokeWithoutEngine(t *testing.T) {
	inv := &Invocation{State: &State{}}
	if err := inv.Invoke(Call{}).Err; err == nil || err.Error() != "no engine configured" {
		t.Fatalf("error = %v; want no engine configured", err)
	}
}
