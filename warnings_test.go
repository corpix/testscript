// Tests for the deprecation-warning channel: emission from handlers,
// transcript rendering, host-readable collection, and deduplication across
// repeated block execution.

package testscript_test

import (
	"context"
	"strings"
	"testing"

	"git.tatikoma.dev/corpix/testscript"
)

func TestDeprecationWarnings(t *testing.T) {
	h := newHarness(t, context.Background(), nil, nil)
	mustRegister(t, h, "blocky", &blockRecorder{h: h, times: 3})
	mustRegister(t, h, "oldway", testscript.Command(
		testscript.CmdUsage{
			Summary: "use the deprecated form",
		},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			inv.Deprecate("write newway instead")
			h.appendLog("oldway ran")
			return nil, nil
		}},
	))

	// blocky re-executes the same statement three times: three runs, one
	// warning.
	out := h.run(t, "oldway\noldway\nblocky 3 do\noldway\nend\n")
	if want := []string{
		"oldway ran",
		"oldway ran",
		"blocky 3 empty=false",
		"oldway ran",
		"oldway ran",
		"oldway ran",
	}; strings.Join(
		h.log,
		"|",
	) != strings.Join(
		want,
		"|",
	) {
		t.Errorf("log = %q; want every execution to run", h.log)
	}

	// Warnings are recorded once per statement, in first-observed order,
	// and rendered into the transcript at the emitting statement.
	warnings := h.state.Warnings()
	if len(warnings) != 3 {
		t.Fatalf("warnings = %v; want one per distinct statement", warnings)
	}
	for i, wantLine := range []int{1, 2, 4} {
		w := warnings[i]
		if w.Kind != testscript.Deprecated {
			t.Errorf("warnings[%d].Kind = %v; want deprecated", i, w.Kind)
		}
		if w.File != "testscript.txt" || w.Line != wantLine {
			t.Errorf("warnings[%d] = %s:%d; want testscript.txt:%d", i, w.File, w.Line, wantLine)
		}
		if w.Message != "write newway instead" {
			t.Errorf("warnings[%d].Message = %q", i, w.Message)
		}
	}
	if n := strings.Count(out, "[deprecated]"); n != 3 {
		t.Errorf("transcript renders the warning %d times; want once per statement:\n%s", n, out)
	}

	// Warnings accumulate across scripts executed on the same state, still
	// deduplicated.
	h.run(t, "oldway\n")
	if got := len(h.state.Warnings()); got != 3 {
		t.Errorf("warnings = %d; want the earlier statements deduplicated", got)
	}
}
