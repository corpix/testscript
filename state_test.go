// Tests for the State environment primitives: Setenv, Unsetenv, and the
// environment-list invariants they maintain.

package testscript

import (
	"context"
	"slices"
	"testing"
)

func TestUnsetenv(t *testing.T) {
	s, err := NewState(context.Background(), t.TempDir(), []string{"A=one", "B=two"})
	if err != nil {
		t.Fatal(err)
	}

	// Unsetting a set variable removes it from lookups, expansion, and the
	// environment list subprocesses inherit.
	if err := s.Unsetenv("A"); err != nil {
		t.Fatal(err)
	}
	if v, ok := s.LookupEnv("A"); ok {
		t.Errorf("LookupEnv(A) = %q, true; want it unset", v)
	}
	if got := s.ExpandEnv("[$A]", false); got != "[]" {
		t.Errorf("ExpandEnv = %q; want the unset variable to expand to empty", got)
	}
	if slices.Contains(s.Environ(), "A=one") {
		t.Errorf("Environ = %q; want A removed", s.Environ())
	}

	// Unsetting a variable that is not set does nothing.
	before := s.Environ()
	if err := s.Unsetenv("A"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Environ(), before) {
		t.Errorf("Environ = %q; want it unchanged after unsetting an absent variable", s.Environ())
	}

	// The remaining variables are untouched.
	if v, ok := s.LookupEnv("B"); !ok || v != "two" {
		t.Errorf("LookupEnv(B) = %q, %v; want it preserved", v, ok)
	}
}

// TestUnsetenvKeepsList pins the environment-list invariant: the list stays
// non-nil even when the last variable is removed, because a nil Env makes a
// subprocess inherit the host process's environment.
func TestUnsetenvKeepsList(t *testing.T) {
	s, err := NewState(context.Background(), t.TempDir(), []string{"A=one"})
	if err != nil {
		t.Fatal(err)
	}
	mustUnset := func(key string) {
		t.Helper()
		if err := s.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	mustUnset("A")
	mustUnset("PWD")
	if s.env == nil {
		t.Error("s.env is nil; want an empty non-nil list so subprocesses inherit nothing")
	}
	if len(s.env) != 0 {
		t.Errorf("s.env = %q; want it empty", s.env)
	}
}

// TestUnsetenvKeepsSpecialEntries pins that removing a variable leaves
// entries that are not simple KEY=VALUE pairs — such as the Windows-style
// "=C:" pseudo-entries — untouched.
func TestUnsetenvKeepsSpecialEntries(t *testing.T) {
	s, err := NewState(context.Background(), t.TempDir(), []string{"A=one", "=C:=hidden"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Unsetenv("A"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(s.Environ(), "=C:=hidden") {
		t.Errorf("Environ = %q; want the special entry preserved", s.Environ())
	}
}
