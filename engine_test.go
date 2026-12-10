// Characterization tests for the execution engine.
//
// They pin the current behavior of the transcript, conditions, negation and
// tolerance prefixes, background commands, cancellation, stop, and source
// locations. Deficiencies that the execution core refactoring intentionally
// corrects are marked with "deficient:" comments; when a correction lands, the
// corresponding expectation is updated in the same commit.

package script

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var testElapsed = regexp.MustCompile(`\(\d+\.\d+s\)`)

func testEngine() *Engine {
	e := &Engine{Cmds: DefaultCmds(), Conds: DefaultConds()}
	// Mirror the "exec" condition that scripttest adds, so background tests
	// can guard subprocesses portably.
	e.Conds["exec"] = CachedCondition("<suffix> names an executable in the process PATH",
		func(name string) (bool, error) {
			_, err := exec.LookPath(name)
			return err == nil, nil
		})
	return e
}

// scriptResult carries the outcome of one runScript invocation.
type scriptResult struct {
	Transcript string // elapsed times collapse to "(ELAPSED)"
	Workdir    string
	State      *State
	Err        error
}

// Text renders the error with the work directory collapsed to "$WORK".
func (r *scriptResult) Text() string {
	if r.Err == nil {
		return ""
	}
	return strings.ReplaceAll(r.Err.Error(), r.Workdir, "$WORK")
}

// runScript executes script in a fresh State whose working directory is a
// fresh directory seeded with files.
//
// runScript does not close the State: tests that start background commands
// must call CloseAndWait themselves.
func runScript(t *testing.T, ctx context.Context, e *Engine, env []string, files map[string]string, script string) *scriptResult {
	t.Helper()
	if env == nil {
		env = []string{"PATH=" + os.Getenv("PATH")}
	}
	dir := t.TempDir()
	for name, data := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0666); err != nil {
			t.Fatal(err)
		}
	}
	s, err := NewState(ctx, dir, env)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	err = e.Execute(s, "script.txt", bufio.NewReader(strings.NewReader(script)), &log)
	return &scriptResult{
		Transcript: strings.ReplaceAll(testElapsed.ReplaceAllString(log.String(), "(ELAPSED)"), dir, "$WORK"),
		Workdir:    dir,
		State:      s,
		Err:        err,
	}
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestTranscriptSections(t *testing.T) {
	script := `# first section
echo hi

# second section
stdout 'hi'
`
	want := `# first section (ELAPSED)
> echo hi
[stdout]
hi
# second section (ELAPSED)
> stdout 'hi'
matched: hi
`
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != want {
		t.Errorf("transcript:\n got:\n%s\nwant:\n%s", res.Transcript, want)
	}
}

func TestTranscriptQuietDiscardsSuccessfulSections(t *testing.T) {
	e := testEngine()
	e.Quiet = true
	script := "# only section\necho hi\n"
	want := "# only section (ELAPSED)\n"
	res := runScript(t, context.Background(), e, nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != want {
		t.Errorf("transcript:\n got: %q\nwant: %q", res.Transcript, want)
	}
}

func TestTranscriptEmptySection(t *testing.T) {
	// A section header with no commands is closed by a bare newline instead
	// of an elapsed time.
	res := runScript(t, context.Background(), testEngine(), nil, nil, "# empty section\n")
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != "# empty section\n" {
		t.Errorf("transcript: %q", res.Transcript)
	}
}

func TestConditionGuards(t *testing.T) {
	script := "[GOOS:plan9] echo never\n[!GOOS:plan9] echo always\n"
	want := "> [GOOS:plan9] echo never\n[condition not met]\n> [!GOOS:plan9] echo always\n[stdout]\nalways\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != want {
		t.Errorf("transcript:\n got:\n%s\nwant:\n%s", res.Transcript, want)
	}
}

// A suffix value that does not match is simply an inactive condition, not an
// error, even when the suffix carries extra separators.
func TestConditionSuffixMismatchIsNotAnError(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "[GOOS:linux:extra] echo x\n")
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if !strings.Contains(res.Transcript, "[condition not met]") {
		t.Errorf("transcript: %q", res.Transcript)
	}
}

func TestConditionErrors(t *testing.T) {
	tests := []struct {
		line    string
		wantErr string
	}{
		{line: "[nosuch] echo x", wantErr: `script.txt:1: unknown condition "nosuch"`},
		{line: "[GOOS] echo x", wantErr: `script.txt:1: condition "GOOS" requires a suffix`},
		{line: "[nosuch:x] echo x", wantErr: `script.txt:1: unknown condition prefix "nosuch"`},
		{line: "[GOOS:linux] [GOOS] echo x", wantErr: `script.txt:1: condition "GOOS" requires a suffix`},
	}
	for _, tt := range tests {
		res := runScript(t, context.Background(), testEngine(), nil, nil, tt.line+"\n")
		if res.Err == nil || res.Err.Error() != tt.wantErr {
			t.Errorf("%q: error = %v; want %q", tt.line, res.Err, tt.wantErr)
		}
	}
}

func TestStopHaltsScriptWithoutError(t *testing.T) {
	script := "echo before\nstop done\necho after\n"
	want := "> echo before\n[stdout]\nbefore\n> stop done\nstop: done\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != want {
		t.Errorf("transcript:\n got:\n%s\nwant:\n%s", res.Transcript, want)
	}
}

func TestStopWithoutMessage(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "stop\n")
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if !strings.Contains(res.Transcript, "> stop\nstop\n") {
		t.Errorf("transcript: %q", res.Transcript)
	}
}

// TestNegationAndTolerance pins the semantics of the ! and ? prefixes,
// including the deficiencies corrected by the classification commit:
//
//   - a usage error, an unclassified start failure, or cancellation reported
//     under ! counts as an expected failure today;
//   - the same outcomes are tolerated under ? today;
//   - unknown commands and background misuse fail regardless of prefix.
func TestNegationAndTolerance(t *testing.T) {
	tests := []struct {
		name string

		line     string
		canceled bool

		wantErr string // "" when the line must pass
		// deficient marks outcomes corrected by the classification commit;
		// the expectation documents the behavior being fixed.
		deficient string
	}{
		{
			name: "negated assertion failure passes",
			line: "! exists missing.txt",
		},
		{
			name: "negated operation failure passes",
			line: "! cat missing.txt",
		},
		{
			name:    "negated success fails",
			line:    "! echo hi",
			wantErr: "unexpected success",
		},
		{
			// deficient: a usage error must not satisfy a negative assertion
			name:      "negated usage error passes",
			line:      "! cmp onearg",
			deficient: "usage errors satisfy negative assertions",
		},
		{
			// deficient: a usage error must not satisfy a negative assertion
			name:      "negated invalid duration passes",
			line:      "! sleep notaduration",
			deficient: "usage errors satisfy negative assertions",
		},
		{
			// deficient: a usage error must not satisfy a negative assertion
			name:      "negated invalid regexp passes",
			line:      "! stdout '['",
			deficient: "usage errors satisfy negative assertions",
		},
		{
			// deficient: an unclassified start failure must not satisfy a
			// negative assertion
			name:      "negated start failure passes",
			line:      "! exec /nonexistent-dir-xyz/prog",
			deficient: "unclassified errors satisfy negative assertions",
		},
		{
			name:    "negated unknown command fails",
			line:    "! unknown-cmd",
			wantErr: "unknown command",
		},
		{
			name:     "negated cancellation fails",
			line:     "! sleep 5s",
			canceled: true,
			wantErr:  "context canceled",
		},
		{
			name: "tolerated assertion failure passes",
			line: "? exists missing.txt",
		},
		{
			name: "tolerated operation failure passes",
			line: "? cat missing.txt",
		},
		{
			name: "tolerated success passes",
			line: "? echo hi",
		},
		{
			// deficient: a usage error is not an expected failure
			name:      "tolerated usage error passes",
			line:      "? cmp onearg",
			deficient: "usage errors are tolerated by ?",
		},
		{
			// deficient: an unclassified start failure is not an expected failure
			name:      "tolerated start failure passes",
			line:      "? exec /nonexistent-dir-xyz/prog",
			deficient: "unclassified errors are tolerated by ?",
		},
		{
			name:    "unknown command fails under ?",
			line:    "? unknown-cmd",
			wantErr: "unknown command",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.canceled {
				ctx = canceledContext()
			}
			res := runScript(t, ctx, testEngine(), nil, nil, tt.line+"\n")
			if tt.deficient != "" {
				t.Logf("deficient behavior being corrected: %s", tt.deficient)
			}
			if tt.wantErr == "" {
				if res.Err != nil {
					t.Fatalf("execute(%q): unexpected error %v (transcript: %s)", tt.line, res.Err, res.Transcript)
				}
				return
			}
			if !strings.Contains(res.Text(), tt.wantErr) {
				t.Fatalf("execute(%q): error = %v; want it to contain %q", tt.line, res.Err, tt.wantErr)
			}
		})
	}
}

// TestToleratedCancellationAttribution pins that a cancellation occurring
// during a '?'-prefixed command is swallowed by the tolerance and reported at
// the loop boundary instead of the command.
// deficient: corrected by the classification commit.
func TestToleratedCancellationAttribution(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)
	defer cancel()
	script := "? sleep 30s\necho after\n"
	res := runScript(t, ctx, testEngine(), nil, nil, script)
	// The loop boundary check runs before the next line is read, so the
	// error is attributed to the last executed line rather than the
	// cancelled command.
	if want := "script.txt:1: context canceled"; res.Text() != want {
		t.Fatalf("error = %v; want %q", res.Err, want)
	}
}

func TestCancellationInterruptsForegroundCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)
	defer cancel()
	res := runScript(t, ctx, testEngine(), nil, nil, "sleep 30s\n")
	if !strings.Contains(res.Text(), "script.txt:1: sleep 30s: context canceled") {
		t.Fatalf("error = %v; want sleep 30s: context canceled", res.Err)
	}
}

func TestDeadlineInterruptsForegroundCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	res := runScript(t, ctx, testEngine(), nil, nil, "sleep 30s\n")
	if res.Err == nil || !errors.Is(res.Err, context.DeadlineExceeded) {
		t.Fatalf("error = %v; want DeadlineExceeded", res.Err)
	}
}

func TestCancellationBeforeFirstCommand(t *testing.T) {
	// The cancellation is reported before any command runs, at line 0.
	res := runScript(t, canceledContext(), testEngine(), nil, nil, "echo hi\n")
	if res.Text() != "script.txt:0: context canceled" {
		t.Fatalf("error = %v; want script.txt:0: context canceled", res.Err)
	}
	if strings.Contains(res.Transcript, "hi") {
		t.Errorf("no command should have run; transcript: %q", res.Transcript)
	}
}

func TestBackgroundCommandsAreJoinedByWait(t *testing.T) {
	script := "sleep 0.05s &\necho foreground\nwait\n"
	want := "> sleep 0.05s &\n> echo foreground\n[stdout]\nforeground\n> wait\n[background] sleep 0.05s\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != want {
		t.Errorf("transcript:\n got:\n%s\nwant:\n%s", res.Transcript, want)
	}
	if res.State.Stdout() != "" || res.State.Stderr() != "" {
		t.Errorf("buffers after wait = (%q, %q); want empty", res.State.Stdout(), res.State.Stderr())
	}
}

func TestBackgroundJoinCollectsOutputInStartOrder(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	script := "[exec:sh] exec sh -c 'echo one' &\n[exec:sh] exec sh -c 'echo two' &\n[exec:sh] wait\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if want := "one\ntwo\n"; res.State.Stdout() != want {
		t.Errorf("stdout buffer = %q; want %q", res.State.Stdout(), want)
	}
	want := "[background] exec sh -c 'echo one'\n[stdout]\none\n[background] exec sh -c 'echo two'\n[stdout]\ntwo\n"
	if !strings.Contains(res.Transcript, want) {
		t.Errorf("transcript:\n%s\nwant it to contain:\n%s", res.Transcript, want)
	}
}

func TestBackgroundFailureIsReportedByWait(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	script := "[exec:sh] exec sh -c 'exit 7' &\n[exec:sh] wait\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	want := `script.txt:2: wait: script.txt:1: exec sh -c 'exit 7': exit status 7`
	if res.Text() != want {
		t.Fatalf("error = %v; want %q", res.Err, want)
	}
}

func TestBackgroundStartClearsBuffers(t *testing.T) {
	script := "echo hi\nsleep 0.01s &\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.State.Stdout() != "" {
		t.Errorf("stdout buffer after background start = %q; want empty", res.State.Stdout())
	}
	// The pending background command is cancelled by the close and its
	// outcome is reported.
	closeErr := res.State.CloseAndWait(io.Discard)
	if closeErr == nil || !strings.Contains(closeErr.Error(), "sleep 0.01s: context canceled") {
		t.Fatalf("close: %v; want sleep 0.01s: context canceled", closeErr)
	}
}

func TestNonAsyncCommandCannotBeBackground(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "echo hi &\n")
	want := "script.txt:1: echo hi: command cannot be run in background"
	if res.Text() != want {
		t.Fatalf("error = %v; want %q", res.Err, want)
	}
}

func TestCloseAndWaitReapsPendingBackgroundCommands(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "sleep 60s &\n")
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	var closeLog bytes.Buffer
	closeErr := res.State.CloseAndWait(&closeLog)
	want := "script.txt:1: sleep 60s: context canceled"
	if closeErr == nil || closeErr.Error() != want {
		t.Fatalf("CloseAndWait: %v; want %q", closeErr, want)
	}
	if want := "[background] sleep 60s\n[context canceled]\n"; closeLog.String() != want {
		t.Errorf("close log = %q; want %q", closeLog.String(), want)
	}
	if !strings.Contains(res.Transcript, "> sleep 60s &") {
		t.Errorf("transcript: %q", res.Transcript)
	}
}

func TestRegexpArgsEndToEnd(t *testing.T) {
	script := `grep -count=1 $PAT data.txt
! grep -count=2 $PAT data.txt
grep -count=2 a.c data.txt
echo a.c
stdout -count=1 $PAT
grep -q $PAT data.txt
`
	files := map[string]string{"data.txt": "abc\na.c\n"}
	res := runScript(t, context.Background(), testEngine(), []string{"PATH=" + os.Getenv("PATH"), "PAT=a.c"}, files, script)
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
}

// TestCommandErrorFields pins the diagnostic frame of a failing command.
func TestCommandErrorFields(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "cat missing.txt\n")
	var cmdErr *CommandError
	if !errors.As(res.Err, &cmdErr) {
		t.Fatalf("error = %v (%T); want *CommandError", res.Err, res.Err)
	}
	if cmdErr.File != "script.txt" || cmdErr.Line != 1 || cmdErr.Op != "cat" {
		t.Errorf("frame = %v; want script.txt:1 cat", cmdErr)
	}
	if len(cmdErr.Args) != 1 || cmdErr.Args[0] != "missing.txt" {
		t.Errorf("args = %q; want [missing.txt]", cmdErr.Args)
	}
	want := "script.txt:1: cat missing.txt: open $WORK/missing.txt: no such file or directory"
	if res.Text() != want {
		t.Errorf("error text = %v; want %q", res.Err, want)
	}
}

// TestParseErrorFollowsEarlierStatements pins lazy parsing: a parse error on
// line N is reported only after lines 1..N-1 have executed.
func TestParseErrorFollowsEarlierStatements(t *testing.T) {
	script := "echo ok\n'oops\n"
	res := runScript(t, context.Background(), testEngine(), nil, nil, script)
	if res.Text() != "script.txt:2: unterminated quoted argument" {
		t.Fatalf("error = %v; want script.txt:2: unterminated quoted argument", res.Err)
	}
	if !strings.Contains(res.Transcript, "> echo ok") {
		t.Errorf("earlier statements should have executed; transcript: %q", res.Transcript)
	}
}

// TestHelpUnknownCommandPanics documents a deficiency corrected by the
// classification commit: 'help' with an unknown command name dereferences a
// nil command.
// deficient: corrected in the classification commit.
func TestHelpUnknownCommandPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected nil-command panic for help with an unknown command")
		}
	}()
	runScript(t, context.Background(), testEngine(), nil, nil, "help nosuchcmd\n")
}

// TestHelpUnknownConditionSilentlySucceeds documents a deficiency corrected by
// the classification commit: the ListConds error is discarded, so 'help' with
// an unknown condition name succeeds without producing any output.
// deficient: corrected in the classification commit.
func TestHelpUnknownConditionSilentlySucceeds(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "help [nosuch]\n")
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if res.Transcript != "> help [nosuch]\n" {
		t.Errorf("transcript: %q", res.Transcript)
	}
}

func TestHelpListsCommands(t *testing.T) {
	res := runScript(t, context.Background(), testEngine(), nil, nil, "help grep\n")
	if res.Err != nil {
		t.Fatalf("execute: %v", res.Err)
	}
	if !strings.Contains(res.Transcript, "grep [-count=N] [-q] 'pattern'") {
		t.Errorf("transcript: %q", res.Transcript)
	}
}
