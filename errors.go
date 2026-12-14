package testscript

import (
	"context"
	"errors"
	"fmt"

	"git.tatikoma.dev/corpix/testscript/internal/errtree"
)

// ErrUnexpectedSuccess indicates that a script command that was expected to
// fail (as indicated by a "!" prefix) instead completed successfully.
var ErrUnexpectedSuccess = errors.New("unexpected success")

// ErrOperation and ErrAssertion mark the two kinds of command failure that a
// negative assertion ("!") can expect, and the only failures that the "?"
// prefix tolerates. They are rarely compared directly; handlers attach them
// with [OperationFailed] and [Assertion], and outcomes are inspected with [errors.Is].
var (
	ErrOperation = errors.New("operation failed")
	ErrAssertion = errors.New("assertion failed")
)

// ErrUsage may be returned by a Command to indicate that it was called with
// invalid arguments.
var ErrUsage = errors.New("invalid usage")

// ErrShutdownIncomplete marks a CloseAndWait error when operations are
// still active and their scopes cannot complete teardown.
var ErrShutdownIncomplete = errors.New("shutdown incomplete")

// OperationFailed returns err classified as an operation failure: the
// command ran and failed. Operation failures can satisfy a negative
// assertion.
func OperationFailed(err error) error {
	return classed(ErrOperation, err)
}

// Assertion returns err classified as an assertion failure: a check performed
// by the command did not hold. Assertion failures can satisfy a negative
// assertion.
func Assertion(err error) error {
	return classed(ErrAssertion, err)
}

// Usage returns err classified as a usage error: the command was invoked with
// invalid arguments. Usage errors are terminal and never satisfy a negative
// assertion.
func Usage(err error) error {
	return classed(ErrUsage, err)
}

// classedError attaches a classification to an error without changing its
// text: the classification and the original error are both visible to
// errors.Is and errors.As through the unwrap chain.
type classedError struct {
	class error
	err   error
}

func classed(class, err error) error {
	if err == nil {
		return nil
	}
	return &classedError{class: class, err: err}
}

func (e *classedError) Error() string { return e.err.Error() }

func (e *classedError) Unwrap() []error { return []error{e.class, e.err} }

// internalError marks errors produced by the engine itself: infrastructure
// and internal failures that no command classified.
type internalError struct{ error }

func (e internalError) Unwrap() error { return e.error }

// internal classifies err as an engine error.
func internal(err error) error {
	if err == nil {
		return nil
	}
	return internalError{err}
}

// outcomeClass describes what an error resulting from a command execution
// represents. Unclassified errors are terminal: they are reported regardless
// of the statement's expectation.
type outcomeClass int

const (
	outcomeUnknown outcomeClass = iota
	outcomeOperation
	outcomeAssertion
	outcomeUsage
	outcomeCanceled
	outcomeControl
	outcomeInternal
)

// classify inspects the error chain of an outcome and reports its class.
// The order is the precedence: a more specific outcome wins over handler
// classifications that wrap it, so an engine error or a cancellation can never
// be reclassified as a negatable failure by a wrapper.
func classify(err error) outcomeClass {
	var stop stopError
	if errors.As(err, &stop) {
		return outcomeControl
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return outcomeCanceled
	}
	var engErr internalError
	if errors.As(err, &engErr) {
		return outcomeInternal
	}
	if errors.Is(err, ErrUsage) {
		return outcomeUsage
	}
	if errors.Is(err, ErrAssertion) {
		return outcomeAssertion
	}
	if errors.Is(err, ErrOperation) {
		return outcomeOperation
	}
	return outcomeUnknown
}

// A CommandError describes an error resulting from attempting to execute a
// specific command.
type CommandError struct {
	Err  error
	File string
	Op   string
	Args []string
	Line int
}

func cmdError(inv *Invocation, err error) *CommandError {
	return &CommandError{
		File: inv.stmt.file,
		Line: inv.stmt.line,
		Op:   inv.stmt.name,
		// Copy: handlers may keep mutating inv.Args after the frame is
		// built, and the diagnostic must not change with it. The result is
		// non-nil even for zero-argument commands.
		Args: append(make([]string, 0, len(inv.Args)), inv.Args...),
		Err:  err,
	}
}

func (e *CommandError) Error() string {
	op := e.Op
	if len(e.Args) > 0 {
		op += " " + quoteArgs(e.Args)
	}
	if e.File == "" {
		// Programmatic statements carry no source location.
		return fmt.Sprintf("%s: %v", op, e.Err)
	}
	return fmt.Sprintf("%s:%d: %s: %v", e.File, e.Line, op, e.Err)
}

func (e *CommandError) Unwrap() error { return e.Err }

// A SourceError attaches a source location to an error produced outside a
// command frame — a structural command validating a declaration it parsed,
// for one — so the diagnostic names the exact span that caused it while the
// error's classification and identity stay untouched. Locate builds one.
type SourceError struct {
	Err      error
	Location SourceLocation
}

func (e *SourceError) Error() string {
	if !e.Location.Valid() {
		return e.Err.Error()
	}
	return e.Location.String() + ": " + e.Err.Error()
}

func (e *SourceError) Unwrap() error { return e.Err }

// Locate attaches loc to err when both are reportable: a nil error stays
// nil, and an invalid location returns err unchanged. The classification is
// the caller's to give, on either side of the call: Usage(Locate(loc, err))
// and Locate(loc, Usage(err)) carry the same chain.
func Locate(loc SourceLocation, err error) error {
	if err == nil || !loc.Valid() {
		return err
	}
	return &SourceError{Err: err, Location: loc}
}

// evaluate applies a statement's expectation to the outcome of its command.
//
// Only explicitly classified operation and assertion failures can satisfy a
// negative assertion or be tolerated by the "?" prefix. Usage errors,
// unclassified errors, engine errors, and cancellation are reported regardless
// of the expectation: they say nothing about what the command would have done.
// Control outcomes are never interpreted as failures.
func evaluate(inv *Invocation, err error) error {
	return evaluateWant(inv.stmt.want, inv, err)
}

func evaluateLogged(inv *Invocation, err error) error {
	result := evaluate(inv, err)
	if result == nil && err != nil {
		label := "expected failure"
		if inv.stmt.want != ExpectFailure {
			label = "tolerated failure"
		}
		inv.State.Logf("[%s] %v\n", label, err)
	}
	return result
}

func evaluateWant(want Expectation, inv *Invocation, err error) error {
	if err == nil {
		if want == ExpectFailure {
			return cmdError(inv, ErrUnexpectedSuccess)
		}
		return nil
	}

	switch classify(err) {
	case outcomeControl:
		// Control outcomes are not failures; propagate them untouched so the
		// statement loop can interpret them.
		return cmdError(inv, err)
	case outcomeOperation, outcomeAssertion:
		if want == ExpectSuccess {
			return cmdError(inv, err)
		}
		return nil
	default:
		return cmdError(inv, err)
	}
}

// isControlStop reports whether err is a pure stop outcome: every leaf of
// its unwrap tree is a stop, so Execute may end the script cleanly. An error
// that carries a stop together with any other failure — a cleanup failure,
// for one — is not pure and must fail the script.
func isControlStop(err error) bool {
	return errtree.AllLeaves(err, func(e error) bool {
		var stop stopError
		return errors.As(e, &stop)
	})
}

// A UsageError reports the valid arguments for a command.
//
// It may be returned in response to invalid arguments.
type UsageError struct {
	Command Cmd
	Name    string
}

func (e *UsageError) Error() string {
	usage := e.Command.Usage()
	suffix := ""
	if e.Command.Handlers().Background != nil {
		suffix = " [&]"
	}
	return fmt.Sprintf("usage: %s %s%s", e.Name, usage.Args, suffix)
}
