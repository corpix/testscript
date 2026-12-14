// Composition tests for the public structural API: immutable statement
// views, source locations, block selection, invocation-based expansion,
// source-aware diagnostics, and a third-party structural command built
// entirely from the public surface.

package testscript_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"git.tatikoma.dev/corpix/testscript"
)

// rawArgs renders parsed arguments as their unexpanded texts.
func rawArgs(args []testscript.Arg) []string {
	out := make([]string, len(args))
	for i, arg := range args {
		var b strings.Builder
		for _, f := range arg {
			b.WriteString(f.Text)
		}
		out[i] = b.String()
	}
	return out
}

// mustSucceed runs a script that must pass and returns the harness log.
func mustSucceed(t *testing.T, h *harness, script string) []string {
	t.Helper()
	h.run(t, script)
	return h.log
}

// TestProbeStatementMetadata pins the metadata a structural command sees:
// command name, raw arguments, conditions, expectation, background intent,
// operation name, delimiters, and the exact spans.
func TestProbeStatementMetadata(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "probe", testscript.Command(
		testscript.CmdUsage{Summary: "dump the block's immediate statements", Block: "<statements...>"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			for st := range inv.Block().Statements() {
				h.appendLog(fmt.Sprintf(
					"%s raw=%q conds=%q want=%s bg=%t op=%q loc=%v header=%v open=%v close=%v",
					st.Name(), rawArgs(st.Args()), st.Conditions(), st.Expectation(),
					st.Background(), st.OperationName(),
					st.Location(), st.HeaderLocation(), st.OpenLocation(), st.CloseLocation()))
			}
			return nil
		})}))
	mustSucceed(t, h, `probe do
! [exec:sh] deploy $HOST 'a b' &worker do
    echo inside
end
plain
end
`)
	want := []string{
		`deploy raw=["$HOST" "a b"] conds=["[exec:sh]"] want=failure bg=true op="worker" ` +
			`loc=testscript.txt:2:1-4:4 header=testscript.txt:2:1-31 open=testscript.txt:2:40-42 close=testscript.txt:4:1-4`,
		`plain raw=[] conds=[] want=success bg=false op="" ` +
			`loc=testscript.txt:5:1-6 header=testscript.txt:5:1-6 open=? close=?`,
	}
	if !slices.Equal(h.log, want) {
		t.Errorf("log:\n got %q\nwant %q", h.log, want)
	}
}

// TestSourceOffsets pins the coordinate conventions: one-based lines and
// byte columns, zero-based byte offsets that include CRLF's two terminator
// bytes, and byte-exact round trips through the original script.
func TestSourceOffsets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
		want   []string
	}{
		{
			name:   "lf",
			script: "echo one\necho two\n",
			want:   []string{`echo loc=testscript.txt:2:1-9`, `echo loc=testscript.txt:3:1-9`},
		},
		{
			name:   "crlf",
			script: "echo one\r\necho two\r\n",
			want:   []string{`echo loc=testscript.txt:2:1-9`, `echo loc=testscript.txt:3:1-9`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, context.Background(), nil, nil)
			mustRegister(t, h, "probe", testscript.Command(
				testscript.CmdUsage{Summary: "dump statement locations", Block: "<statements...>"},
				testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
					for st := range inv.Block().Statements() {
						loc := st.Location()
						// The offsets round-trip against the statements'
						// script.
						if src := tc.script[loc.Start.Offset-9 : loc.End.Offset-9]; src != st.Text() {
							t.Errorf(
								"offsets %d:%d cover %q; want %q",
								loc.Start.Offset,
								loc.End.Offset,
								src,
								st.Text(),
							)
						}
						h.appendLog(fmt.Sprintf("%s loc=%v", st.Name(), loc))
					}
					return nil
				})}))
			if got := mustSucceed(t, h, "probe do\n"+tc.script+"end\n"); !slices.Equal(got, tc.want) {
				t.Errorf("log:\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}

// TestUnicodePositions pins that columns count bytes, consistent with the
// parser and the tree-sitter integration: a two-byte rune advances the
// column by two.
func TestUnicodePositions(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "fragments", testscript.Command(
		testscript.CmdUsage{Summary: "dump the first statement's fragments", Block: "<statements...>"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			st := inv.Block().At(0)
			for i, arg := range st.Args() {
				for j, f := range arg {
					h.appendLog(fmt.Sprintf("arg%d.frag%d %q quoted=%t %v", i, j, f.Text, f.Quoted, f.Location))
				}
			}
			return nil
		})}))
	mustSucceed(t, h, "fragments do\n    echo é 中\nend\n")
	want := []string{
		`arg0.frag0 "é" quoted=false testscript.txt:2:10-12`,
		`arg1.frag0 "中" quoted=false testscript.txt:2:13-16`,
	}
	if !slices.Equal(h.log, want) {
		t.Errorf("log:\n got %q\nwant %q", h.log, want)
	}
}

// TestBlockShape pins the block views: Len, iteration, the empty-versus-nil
// distinction, and the invalid location of an empty block.
func TestBlockShape(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "count", testscript.Command(
		testscript.CmdUsage{Summary: "log the block's shape", Block: "<statements...>"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			blk := inv.Block()
			var got []string
			for st := range blk.Statements() {
				got = append(got, st.Name())
			}
			h.appendLog(fmt.Sprintf("len=%d valid=%t stmts=%q", blk.Len(), blk.Location().Valid(), got))
			return nil
		})}))
	mustSucceed(t, h, "count do\nend\ncount do\n    echo x\nend\n")
	want := []string{"len=0 valid=false stmts=[]", "len=1 valid=true stmts=[\"echo\"]"}
	if !slices.Equal(h.log, want) {
		t.Errorf("log:\n got %q\nwant %q", h.log, want)
	}

	// An ordinary statement reports no block; an absent block is nil while
	// a supplied empty block is an empty, non-nil one.
	h2 := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h2, "shape", testscript.Command(
		testscript.CmdUsage{Summary: "log the block's presence", Block: "<statements...>"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			blk := inv.Block()
			h2.appendLog(fmt.Sprintf("nil=%t empty=%t", blk == nil, blk.Empty()))
			return nil
		})}))
	mustSucceed(t, h2, "shape\nshape do\nend\n")
	want2 := []string{"nil=true empty=true", "nil=false empty=true"}
	if !slices.Equal(h2.log, want2) {
		t.Errorf("log:\n got %q\nwant %q", h2.log, want2)
	}
}

// TestStatementViewsAreImmutable pins that the views defend the parsed
// program: mutating returned argument or condition slices cannot change
// what later inspection sees, and repeated inspection is stable.
func TestStatementViewsAreImmutable(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "mutate", testscript.Command(
		testscript.CmdUsage{Summary: "inspect, mutate the views, inspect again", Block: "<statements...>"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			st := inv.Block().At(0)
			args := st.Args()
			if len(args) == 0 {
				return errors.New("want arguments")
			}
			args[0][0].Text = "MUTATED"
			conds := st.Conditions()
			if len(conds) > 0 {
				conds[0].Tag = "MUTATED"
			}
			h.appendLog(fmt.Sprintf("after: %q %q", rawArgs(st.Args()), st.Conditions()))
			for again := range inv.Block().Statements() {
				h.appendLog(fmt.Sprintf("again: %q", rawArgs(again.Args())))
			}
			return nil
		})}))
	mustSucceed(t, h, "mutate do\n    note $V\nend\n")
	want := []string{`after: ["$V"] []`, `again: ["$V"]`}
	if !slices.Equal(h.log, want) {
		t.Errorf("log:\n got %q\nwant %q", h.log, want)
	}
}

// TestExpandWithoutExecution pins the expansion primitive: parsed arguments
// expand against the environment current at each expansion, with no word
// splitting and no interpreter state changes, while the same block's own
// execution still expands through the dispatcher.
func TestExpandWithoutExecution(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "note", h.noteCmd())
	mustRegister(t, h, "expandtwice", testscript.Command(
		testscript.CmdUsage{
			Summary: "expand the first statement twice, executing the block between",
			Block:   "<statements...>",
		},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			for range 2 {
				expanded, err := inv.Expand(inv.Block().At(0).Args())
				if err != nil {
					return err
				}
				h.appendLog("expanded " + strings.Join(expanded, " "))
				if err := inv.InvokeBlock().Err; err != nil {
					return err
				}
			}
			return nil
		})},
	))
	mustSucceed(t, h, `env V=first
expandtwice do
    note $V
    env V=changed
end
`)
	want := []string{"expanded first", "first", "expanded changed", "changed"}
	if !slices.Equal(h.log, want) {
		t.Errorf("log:\n got %q\nwant %q", h.log, want)
	}
	if v, _ := h.state.LookupEnv("V"); v != "changed" {
		t.Errorf("V = %q; want the block's mutation to persist", v)
	}
}

// TestExpandWithoutState pins that a frame with no state cannot expand.
func TestExpandWithoutState(t *testing.T) {
	inv := &testscript.Invocation{}
	if _, err := inv.Expand(nil); err == nil || err.Error() != "no state configured" {
		t.Fatalf("err = %v; want no state configured", err)
	}
}

// TestLocateClassifies pins the source-aware diagnostic helpers: nil errors
// stay nil, invalid locations pass through, the location renders into the
// message, and classification survives on either side of the call.
func TestLocateClassifies(t *testing.T) {
	loc := testscript.SourceLocation{
		File:  "script.txt",
		Start: testscript.SourcePosition{Line: 3, Column: 7, Offset: 40},
		End:   testscript.SourcePosition{Line: 3, Column: 12, Offset: 45},
	}
	if err := testscript.Locate(loc, nil); err != nil {
		t.Errorf("Locate(loc, nil) = %v; want nil", err)
	}
	if err := testscript.Locate(testscript.SourceLocation{}, errBoom); !errors.Is(err, errBoom) {
		t.Errorf("Locate(invalid, err) = %v; want the error unchanged", err)
	}

	usage := testscript.Usage(errors.New("bad pattern"))
	located := testscript.Locate(loc, usage)
	if !errors.Is(located, testscript.ErrUsage) || !errors.Is(located, usage) {
		t.Errorf("located = %v; want the usage classification preserved", located)
	}
	if want := "script.txt:3:7-12: bad pattern"; located.Error() != want {
		t.Errorf("located = %q; want %q", located, want)
	}

	wrapped := testscript.Locate(loc, testscript.Usage(errors.New("bad pattern")))
	if !errors.Is(wrapped, testscript.ErrUsage) {
		t.Errorf("wrapped = %v; want the classification preserved on the inside", wrapped)
	}
	var se *testscript.SourceError
	if !errors.As(wrapped, &se) || se.Location != loc {
		t.Errorf("wrapped = %v; want the source error reachable with its location", wrapped)
	}
	if !loc.Valid() {
		t.Error("a recorded location reported invalid")
	}
	if (testscript.SourceLocation{}).Valid() {
		t.Error("the zero location reported valid")
	}
}

// planCmd is the third-party structural command: it interprets step
// declarations of its block, using only the public structural API — never
// executing its block as a program, and never registering step itself.
//
//	plan do
//	    step prepare do
//	        echo preparing
//	    end
//	end
//
// With --after NAME, only the declarations after the named step run,
// selected as one contiguous fragment of the parsed block.
type planCmd struct {
	h *harness
}

func (p *planCmd) Handlers() testscript.Handlers {
	return testscript.Handlers{Foreground: testscript.Inline(p.Run)}
}

func (p *planCmd) Usage() *testscript.CmdUsage {
	return &testscript.CmdUsage{
		Summary: "run the step declarations of the block",
		Args:    "[--after NAME]",
		Block:   "<step declarations...>",
	}
}

func (p *planCmd) Run(inv *testscript.Invocation) error {
	blk := inv.Block()
	if blk == nil {
		return testscript.ErrUsage
	}
	after := ""
	switch {
	case len(inv.Args) == 0:
	case len(inv.Args) == 2 && inv.Args[0] == "--after":
		after = inv.Args[1]
	default:
		return testscript.ErrUsage
	}

	type step struct {
		name  string
		block *testscript.Block
	}
	var steps []step
	for st := range blk.Statements() {
		if st.Name() != "step" {
			return testscript.Usage(testscript.Locate(st.HeaderLocation(),
				fmt.Errorf("unexpected %q declaration in a plan; write step", st.Name())))
		}
		if len(st.Conditions()) > 0 || st.Expectation() != testscript.ExpectSuccess || st.Background() {
			return testscript.Usage(testscript.Locate(st.HeaderLocation(),
				errors.New("plan declarations are plain steps")))
		}
		if st.Block() == nil {
			return testscript.Usage(testscript.Locate(st.Location(),
				errors.New("a step declaration requires a block")))
		}
		if len(st.Args()) != 1 {
			return testscript.Usage(testscript.Locate(st.HeaderLocation(),
				errors.New("a step declaration takes exactly one name")))
		}
		names, err := inv.Expand(st.Args())
		if err != nil {
			return err
		}
		steps = append(steps, step{name: names[0], block: st.Block()})
	}

	if after != "" {
		start := -1
		for i, s := range steps {
			if s.name == after {
				start = i + 1
				break
			}
		}
		if start < 0 {
			return testscript.Usage(fmt.Errorf("no step named %q", after))
		}
		// One contiguous fragment of the parsed block: the original
		// statements, with their original source locations.
		blk = blk.Slice(start, blk.Len())
		steps = nil
		for st := range blk.Statements() {
			names, err := inv.Expand(st.Args())
			if err != nil {
				return err
			}
			steps = append(steps, step{name: names[0], block: st.Block()})
		}
	}

	for _, s := range steps {
		p.h.appendLog("plan " + s.name)
		if err := inv.Invoke(testscript.Call{Block: s.block}).Err; err != nil {
			return err
		}
	}
	return nil
}

func TestPlanStructuralCommand(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "plan", &planCmd{h: h})

	mustSucceed(t, h, `plan do
    step prepare do
        echo preparing
    end

    step verify do
        echo verifying
    end
end
`)
	want := []string{"plan prepare", "plan verify"}
	if !slices.Equal(h.log, want) {
		t.Fatalf("log:\n got %q\nwant %q", h.log, want)
	}
	if got := h.state.Stdout(); got != "verifying\n" {
		t.Errorf("stdout = %q; want the last step's output", got)
	}

	// --after executes one contiguous fragment: the named step and the ones
	// before it are validated but never run.
	h2 := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h2, "note", h2.noteCmd())
	mustRegister(t, h2, "plan", &planCmd{h: h2})
	mustSucceed(t, h2, `plan --after first do
    step first do
        note first
    end
    step second do
        note second
    end
    step third do
        note third
    end
end
`)
	want2 := []string{"plan second", "second", "plan third", "third"}
	if !slices.Equal(h2.log, want2) {
		t.Errorf("log:\n got %q\nwant %q", h2.log, want2)
	}

	// step is not a registered command: outside plan it is unknown.
	err := h2.runErr(t, "step x do\necho y\nend\n")
	if !strings.Contains(err.Error(), "unknown command") {
		t.Errorf("err = %v; want step to be unregistered", err)
	}
}

// TestPlanSourceAwareDiagnostics pins that a structural command's
// validation error is usage-classified and names the offending
// declaration's exact source location.
func TestPlanSourceAwareDiagnostics(t *testing.T) {
	newPlan := func(t *testing.T) *harness {
		t.Helper()
		h := newHarness(t, context.Background(), nil, nil)
		mustRegister(t, h, "plan", &planCmd{h: h})
		return h
	}

	err := newPlan(t).runErr(t, `plan do
    step do
        echo x
    end
end
`)
	if !errors.Is(err, testscript.ErrUsage) {
		t.Fatalf("err = %v; want a usage failure", err)
	}
	// The inner span names the declaration on line 2; the outer frame is
	// the plan statement on line 1.
	if want := "testscript.txt:2:5-9: a step declaration takes exactly one name"; !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v; want it to contain %q", err, want)
	}

	err = newPlan(t).runErr(t, `plan do
    fly do
        echo x
    end
end
`)
	if !errors.Is(err, testscript.ErrUsage) ||
		!strings.Contains(err.Error(), `unexpected "fly" declaration in a plan; write step`) {
		t.Errorf("err = %v; want the unknown declaration rejected at its location", err)
	}

	err = newPlan(t).runErr(t, "plan do\n    echo stray\nend\n")
	if !errors.Is(err, testscript.ErrUsage) ||
		!strings.Contains(err.Error(), `unexpected "echo" declaration in a plan; write step`) {
		t.Errorf("err = %v; want the stray statement rejected", err)
	}
}

// TestSliceExecutionPreservesLocations pins that a statement executed from a
// selected fragment keeps its original source location.
func TestSliceExecutionPreservesLocations(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "slice2", testscript.Command(
		testscript.CmdUsage{Summary: "execute statements 2 and 3 of the block", Block: "<statements...>"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			return inv.Invoke(testscript.Call{Block: inv.Block().Slice(1, 3)}).Err
		})}))
	err := h.runErr(t, `slice2 do
    echo first
    echo second
    exists missing.txt
    echo fourth
end
`)
	if !errors.Is(err, testscript.ErrAssertion) {
		t.Fatalf("err = %v; want the assertion failure from the sliced statement", err)
	}
	// The failure names the statement's original line: 4, not the slice's
	// relative position.
	if want := "testscript.txt:4"; !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v; want the original location %q", err, want)
	}
	if got := h.state.Stdout(); got != "second\n" {
		t.Errorf("stdout = %q; want only the sliced statements' output", got)
	}
}

// TestSliceOutOfRangePins panics on invalid ranges, like a slice expression.
func TestSliceOutOfRangePins(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "slice", testscript.Command(
		testscript.CmdUsage{Summary: "slice its block", Args: "start end", Block: "<statements...>"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			var start, end int
			if _, err := fmt.Sscanf(strings.Join(inv.Args, " "), "%d %d", &start, &end); err != nil {
				return err
			}
			return inv.Invoke(testscript.Call{Block: inv.Block().Slice(start, end)}).Err
		})}))
	for _, script := range []string{
		"slice 1 2 do\n    echo x\nend\n",
		"slice -1 1 do\n    echo x\nend\n",
		"slice 0 2 do\n    echo x\nend\n",
		"slice 1 0 do\n    echo x\nend\n",
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%q: want the out-of-range slice to panic", script)
				}
			}()
			var log strings.Builder
			_ = h.engine.Execute(h.state, "testscript.txt", bufio.NewReader(strings.NewReader(script)), &log)
		}()
	}
}

// TestNilStatementViewsAreSafe pins that the zero Statement reports
// empty metadata and panics with the formatted message, not a nil
// dereference, on an out-of-range argument index.
func TestNilStatementViewsAreSafe(t *testing.T) {
	var st testscript.Statement
	if st.Name() != "" || len(st.Args()) != 0 || st.Location().Valid() {
		t.Errorf("zero statement = %+v; want empty metadata and no location", st)
	}
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("ArgLocation on the zero statement did not panic")
		}
		if want := "testscript: statement argument index 0 out of range for 0 arguments"; fmt.Sprint(r) != want {
			t.Errorf("panic = %v; want %q", r, want)
		}
	}()
	st.ArgLocation(0)
}

// TestNilBlockSlice pins that a nil block slices like an empty one: only
// its [0, 0) range is valid, yielding an empty block.
func TestNilBlockSlice(t *testing.T) {
	var b *testscript.Block
	empty := b.Slice(0, 0)
	if empty == nil || empty.Len() != 0 {
		t.Fatalf("nil.Slice(0, 0) = %v; want an empty block", empty)
	}
	defer func() {
		if recover() == nil {
			t.Error("nil.Slice(0, 1) did not panic")
		}
	}()
	b.Slice(0, 1)
}

// TestSliceEmptyExecution pins that an empty selection is a valid empty
// block: executing it runs nothing and preserves the streams.
func TestSliceEmptyExecution(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "emit", emitter("kept\n", "diag\n"))
	mustRegister(t, h, "note", h.noteCmd())
	mustRegister(t, h, "tail", testscript.Command(
		testscript.CmdUsage{Summary: "execute the statements after the first", Block: "<statements...>"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			blk := inv.Block()
			return inv.Invoke(testscript.Call{Block: blk.Slice(blk.Len(), blk.Len())}).Err
		})}))
	h.run(t, `emit
tail do
    note unreachable
end
`)
	if len(h.log) != 0 {
		t.Errorf("log = %q; want no execution", h.log)
	}
	if got, want := h.state.Stdout(), "kept\n"; got != want {
		t.Errorf("stdout = %q; want %q preserved", got, want)
	}
	if got, want := h.state.Stderr(), "diag\n"; got != want {
		t.Errorf("stderr = %q; want %q preserved", got, want)
	}
}

// TestRepeatedInspectionAndExecution pins that the same block can be
// inspected any number of times and executed any number of times, with
// stable views throughout.
func TestRepeatedInspectionAndExecution(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "echo", testscript.Echo())
	mustRegister(t, h, "thrice", testscript.Command(
		testscript.CmdUsage{Summary: "inspect and execute the block three times", Block: "<statements...>"},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			for range 3 {
				for st := range inv.Block().Statements() {
					if st.Name() != "echo" {
						return errors.New("want echo statements")
					}
				}
				if err := inv.InvokeBlock().Err; err != nil {
					return err
				}
			}
			return nil
		})}))
	out := h.run(t, "thrice do\n    echo run\nend\n")
	if n := strings.Count(out, "> echo run"); n != 3 {
		t.Errorf("transcript shows %d executions; want 3:\n%s", n, out)
	}
}
