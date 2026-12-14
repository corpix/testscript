// Unit tests for the failure classification and expectation evaluation.

package testscript

import (
	"context"
	"errors"
	"io"
	"testing"
)

var errBoom = errors.New("boom")

func TestFailureClassification(t *testing.T) {
	// Wrappers preserve the error text and keep both the classification and
	// the original error inspectable.
	wrapped := OperationFailed(io.ErrUnexpectedEOF)
	if wrapped.Error() != io.ErrUnexpectedEOF.Error() {
		t.Errorf("text = %q; want %q", wrapped.Error(), io.ErrUnexpectedEOF.Error())
	}
	if !errors.Is(wrapped, ErrOperation) || !errors.Is(wrapped, io.ErrUnexpectedEOF) {
		t.Errorf("wrapped = %v; want it to match ErrOperation and the original error", wrapped)
	}

	// Classification survives framing, as produced by nested invocations.
	framed := &CommandError{Op: "cat", Err: Assertion(io.ErrUnexpectedEOF)}
	if !errors.Is(framed, ErrAssertion) || !errors.Is(framed, io.ErrUnexpectedEOF) {
		t.Errorf("framed = %v; want the classification preserved through the frame", framed)
	}

	tests := []struct {
		name string
		err  error
		want outcomeClass
	}{
		{name: "unclassified", err: errBoom, want: outcomeUnknown},
		{name: "operation", err: OperationFailed(errBoom), want: outcomeOperation},
		{name: "assertion", err: Assertion(errBoom), want: outcomeAssertion},
		{name: "usage sentinel", err: ErrUsage, want: outcomeUsage},
		{name: "usage wrapper", err: Usage(errBoom), want: outcomeUsage},
		{name: "canceled", err: context.Canceled, want: outcomeCanceled},
		{name: "deadline", err: context.DeadlineExceeded, want: outcomeCanceled},
		{name: "wrapped cancellation", err: OperationFailed(context.Canceled), want: outcomeCanceled},
		{name: "control", err: stopError{}, want: outcomeControl},
		{name: "engine", err: internal(errBoom), want: outcomeInternal},
		{
			name: "engine error cannot be reclassified as an operation",
			err:  OperationFailed(internal(errBoom)),
			want: outcomeInternal,
		},
		{
			// An aggregate of joined operation outcomes is engine-classified:
			// it is a report, not a failure of the waiting command itself, so
			// no expectation can absorb it.
			name: "wait aggregate",
			err: internal(errors.Join(&CommandError{
				File: "testscript.txt", Line: 1, Op: "exec", Err: OperationFailed(errBoom),
			})),
			want: outcomeInternal,
		},
	}
	for _, tt := range tests {
		if got := classify(tt.err); got != tt.want {
			t.Errorf("%s: classify(%v) = %v; want %v", tt.name, tt.err, got, tt.want)
		}
	}
}

func TestEvaluate(t *testing.T) {
	op := OperationFailed(errBoom)
	assert := Assertion(errBoom)
	usage := Usage(errBoom)
	canceled := context.Canceled
	stop := stopError{}
	aggregate := internal(errors.Join(&CommandError{Op: "exec", Err: op}))

	mk := func(want Expectation) *Invocation {
		return &Invocation{stmt: &stmt{want: want, name: "x"}}
	}

	tests := []struct {
		name      string
		want      Expectation
		err       error
		expectErr bool
	}{
		{name: "success under success", want: ExpectSuccess, err: nil, expectErr: false},
		{name: "success under negation", want: ExpectFailure, err: nil, expectErr: true},
		{name: "success under tolerance", want: ExpectEither, err: nil, expectErr: false},

		{name: "operation under success", want: ExpectSuccess, err: op, expectErr: true},
		{name: "operation under negation", want: ExpectFailure, err: op, expectErr: false},
		{name: "operation under tolerance", want: ExpectEither, err: op, expectErr: false},

		{name: "assertion under success", want: ExpectSuccess, err: assert, expectErr: true},
		{name: "assertion under negation", want: ExpectFailure, err: assert, expectErr: false},
		{name: "assertion under tolerance", want: ExpectEither, err: assert, expectErr: false},

		{name: "usage under success", want: ExpectSuccess, err: usage, expectErr: true},
		{name: "usage under negation", want: ExpectFailure, err: usage, expectErr: true},
		{name: "usage under tolerance", want: ExpectEither, err: usage, expectErr: true},

		{name: "cancellation under success", want: ExpectSuccess, err: canceled, expectErr: true},
		{name: "cancellation under negation", want: ExpectFailure, err: canceled, expectErr: true},
		{name: "cancellation under tolerance", want: ExpectEither, err: canceled, expectErr: true},

		{name: "unclassified under success", want: ExpectSuccess, err: errBoom, expectErr: true},
		{name: "unclassified under negation", want: ExpectFailure, err: errBoom, expectErr: true},
		{name: "unclassified under tolerance", want: ExpectEither, err: errBoom, expectErr: true},

		{name: "control under success", want: ExpectSuccess, err: stop, expectErr: true},
		{name: "control under negation", want: ExpectFailure, err: stop, expectErr: true},
		{name: "control under tolerance", want: ExpectEither, err: stop, expectErr: true},

		{name: "wait aggregate under success", want: ExpectSuccess, err: aggregate, expectErr: true},
		{name: "wait aggregate under negation", want: ExpectFailure, err: aggregate, expectErr: true},
		{name: "wait aggregate under tolerance", want: ExpectEither, err: aggregate, expectErr: true},
	}

	for _, tt := range tests {
		err := evaluate(mk(tt.want), tt.err)
		if got := err != nil; got != tt.expectErr {
			t.Errorf("%s: evaluate = %v; wantErr %v", tt.name, err, tt.expectErr)
		}
	}
}
