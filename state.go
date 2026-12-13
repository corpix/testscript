package testscript

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"golang.org/x/tools/txtar"
)

// A State encapsulates the current state of a running script engine,
// including the script environment and any running background commands.
type State struct {
	ctx       context.Context
	logWriter io.Writer
	logErr    error
	cancel    context.CancelFunc

	// root is the root scope of the script execution: the owner of resources
	// and operations registered at the top level, disposed by CloseAndWait.
	root *Scope

	envMap       map[string]string // environment mapping (matches env)
	seenWarnings map[warningKey]bool

	workdir string // initial working directory
	pwd     string // current working directory during execution
	stdout  string // standard output from last 'go' command; for 'stdout' command
	stderr  string // standard error from last 'go' command; for 'stderr' command

	env []string // environment list (for os/exec)

	// warnings are the non-failing diagnostics recorded during execution,
	// deduplicated by location, kind, and message, in first-observed order.
	// Recorded from the script goroutine, like every other State access.
	warnings []Warning
	log      bytes.Buffer
	logDepth int

	// invokeDepth is the dispatcher's current nesting depth. It lives on the
	// state rather than on invocation frames so the bound holds even when a
	// handler invokes through a frame it retained from an earlier execution.
	invokeDepth int

	// ShutdownTimeout bounds one teardown cascade: how long owned
	// operations have to stop after cancellation before teardown reports
	// them stuck and refuses to dispose the scope's resources. A disposal
	// drains its stuck child scopes and joins its own operations under one
	// shared bound; each scope disposal begins its own cascade. Zero means
	// the default of five seconds.
	ShutdownTimeout time.Duration

	// executing marks that an [Engine.Execute] is running on this state.
	// Teardown is a host transition that happens after execution returns;
	// CloseAndWait rejects a call made during it.
	executing bool
}

// A WarningKind describes why a warning was recorded.
type WarningKind int

const (
	// Deprecated marks a use of a form that works but is no longer
	// recommended: a replacement exists and the warning names it.
	Deprecated WarningKind = iota + 1
)

func (k WarningKind) String() string {
	switch k {
	case Deprecated:
		return "deprecated"
	default:
		return fmt.Sprintf("WarningKind(%d)", int(k))
	}
}

// A Warning is a non-failing diagnostic: the statement that produced it
// worked, and the message says what to do instead (for Deprecated warnings)
// or what the concern is.
type Warning struct {
	File    string      // the statement's file
	Message string      // what to do about it
	Line    int         // the statement's line
	Kind    WarningKind // why the warning was recorded
}

func (w Warning) String() string {
	return fmt.Sprintf("%s:%d: %s: %s", w.File, w.Line, w.Kind, w.Message)
}

// warningKey deduplicates warnings: one warning per location, kind, and
// message, however often a block re-executes the statement.
type warningKey struct {
	file string
	msg  string
	line int
	kind WarningKind
}

// deprecate records a deprecation warning and renders it into the
// transcript. Deduplicated: a statement re-executed by a loop warns once.
func (s *State) deprecate(file string, line int, msg string) {
	key := warningKey{file: file, line: line, kind: Deprecated, msg: msg}
	if s.seenWarnings == nil {
		s.seenWarnings = make(map[warningKey]bool)
	}
	if s.seenWarnings[key] {
		return
	}
	s.seenWarnings[key] = true
	s.warnings = append(s.warnings, Warning{File: file, Line: line, Kind: Deprecated, Message: msg})
	s.Logf("[deprecated] %s:%d: %s\n", file, line, msg)
}

// Warnings returns the warnings recorded on the state so far — deduplicated
// by location, kind, and message, in first-observed order. Warnings
// accumulate across scripts executed on the same state.
func (s *State) Warnings() []Warning {
	out := make([]Warning, len(s.warnings))
	copy(out, s.warnings)
	return out
}

// NewState returns a new State permanently associated with ctx, with its
// initial working directory in workdir and its initial environment set to
// initialEnv (or os.Environ(), if initialEnv is nil).
//
// The new State also contains pseudo-environment-variables for
// ${/} and ${:} (for the platform's path and list separators respectively),
// but does not pass those to subprocesses.
func NewState(ctx context.Context, workdir string, initialEnv []string) (*State, error) {
	absWork, err := filepath.Abs(workdir)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(ctx)

	// Make a fresh copy of the env slice to avoid aliasing bugs if we ever
	// start modifying it in place; this also establishes the invariant that
	// s.env contains no duplicates.
	env := cleanEnv(initialEnv, absWork)

	envMap := make(map[string]string, len(env))

	// Add entries for ${:} and ${/} to make it easier to write platform-independent
	// paths in scripts.
	envMap["/"] = string(os.PathSeparator)
	envMap[":"] = string(os.PathListSeparator)

	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}

	s := &State{
		ctx:     ctx,
		cancel:  cancel,
		workdir: absWork,
		pwd:     absWork,
		env:     env,
		envMap:  envMap,
	}
	lineage, cancelLineage := context.WithCancel(ctx)
	s.root = &Scope{state: s, ctx: s.ctx, lineage: lineage, cancelLineage: cancelLineage}
	s.Setenv("PWD", absWork)
	return s, nil
}

// CloseAndWait tears the script execution down after [Engine.Execute] has
// returned: it finalizes the root scope — canceling and joining every
// background operation, then running the cleanups registered at the top
// level — cancels the state's context, and flushes the log. It must not be
// called while an execution is active, or from a handler, task, or cleanup:
// teardown is a host transition, and a scope or operation outlives such a
// call only through a contract violation.
//
// If any operation ended in an unexpected state, or an operation did not
// stop in time, CloseAndWait returns a non-nil error, cancels the state's
// context regardless, and the teardown stays retryable: calling it again
// resumes after stuck operations terminate. An error matching
// [ErrShutdownIncomplete] means the host must retain resources needed by
// unfinished operations.
func (s *State) CloseAndWait(log io.Writer) (err error) {
	if s.executing {
		return errors.New("CloseAndWait during active execution")
	}
	// The root scope's disposal finalizes every background operation: they
	// are canceled — with the disposal's own cause, so the report is
	// deterministic — joined, and their outcomes evaluated under their own
	// recorded expectations. The state's context is canceled afterwards:
	// the execution is over either way.
	if log == nil {
		log = io.Discard
	}
	defer func() {
		s.cancel()
		if flushErr := s.flushLog(log); err == nil {
			err = flushErr
		}
	}()
	err = s.root.finalize(s.shutdownDeadline())
	if !s.root.disposed {
		err = classed(ErrShutdownIncomplete, err)
	}
	return err
}

// Chdir changes the State's working directory to the given path.
func (s *State) Chdir(path string) error {
	dir := s.Path(path)
	if _, err := os.Stat(dir); err != nil {
		return &fs.PathError{Op: "Chdir", Path: dir, Err: err}
	}
	s.pwd = dir
	s.Setenv("PWD", dir)
	return nil
}

// Environ returns a copy of the current script environment,
// in the form "key=value".
func (s *State) Environ() []string {
	return append([]string(nil), s.env...)
}

// ExpandEnv replaces ${var} or $var in the string according to the values of
// the environment variables in s. References to undefined variables are
// replaced by the empty string.
func (s *State) ExpandEnv(str string, inRegexp bool) string {
	return os.Expand(str, func(key string) string {
		e := s.envMap[key]
		if inRegexp {
			// Quote to literal strings: we want paths like C:\work\go1.4 to remain
			// paths rather than regular expressions.
			e = regexp.QuoteMeta(e)
		}
		return e
	})
}

// ExtractFiles extracts the files in ar to the state's current directory,
// expanding any environment variables within each name.
//
// The files must reside within the working directory with which the State was
// originally created.
func (s *State) ExtractFiles(ar *txtar.Archive) error {
	wd := s.workdir

	// Add trailing separator to terminate wd.
	// This prevents extracting to outside paths which prefix wd,
	// e.g. extracting to /home/foobar when wd is /home/foo
	if wd == "" {
		panic("s.workdir is unexpectedly empty")
	}
	if !os.IsPathSeparator(wd[len(wd)-1]) {
		wd += string(filepath.Separator)
	}

	for _, f := range ar.Files {
		name := s.Path(s.ExpandEnv(f.Name, false))

		if !strings.HasPrefix(name, wd) {
			return fmt.Errorf("file %#q is outside working directory", f.Name)
		}

		if err := os.MkdirAll(filepath.Dir(name), 0o777); err != nil {
			return err
		}
		if err := os.WriteFile(name, f.Data, 0o666); err != nil {
			return err
		}
	}

	return nil
}

// Getwd returns the directory in which to run the next script command.
func (s *State) Getwd() string { return s.pwd }

// Logf writes output to the script's log without updating its stdout or stderr
// buffers. (The output log functions as a kind of meta-stderr.)
func (s *State) Logf(format string, args ...any) {
	if s.logErr != nil {
		return
	}
	text := fmt.Sprintf(format, args...)
	if s.logDepth > 0 && text != "" {
		indent := strings.Repeat("  ", s.logDepth)
		body := strings.TrimSuffix(text, "\n")
		text = indent + strings.ReplaceAll(body, "\n", "\n"+indent) + text[len(body):]
	}
	if s.logWriter == nil {
		s.log.WriteString(text)
		return
	}
	_, s.logErr = io.WriteString(s.logWriter, text)
}

func (s *State) logOutput(stream, text string) {
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	s.Logf("[%s]\n%s", stream, text)
}

// flushLog writes the contents of the script's log to w and clears the log.
func (s *State) flushLog(w io.Writer) error {
	if s.logErr != nil || s.log.Len() == 0 {
		return s.logErr
	}
	_, err := w.Write(s.log.Bytes())
	s.log.Reset()
	return err
}

// LookupEnv retrieves the value of the environment variable in s named by the key.
func (s *State) LookupEnv(key string) (string, bool) {
	v, ok := s.envMap[key]
	return v, ok
}

// Path returns the absolute path in the host operating system for a
// script-based (generally slash-separated and relative) path.
func (s *State) Path(path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(s.pwd, path)
}

// Setenv sets the value of the environment variable in s named by the key.
func (s *State) Setenv(key, value string) error {
	s.env = cleanEnv(append(s.env, key+"="+value), s.pwd)
	s.envMap[key] = value
	return nil
}

// Unsetenv removes the environment variable named by the key from s.
// Removing a variable that is not set does nothing, and the name is matched
// exactly, like Setenv. The environment list stays non-nil, so a subprocess
// of a state without any variables inherits nothing rather than the host
// process's environment.
func (s *State) Unsetenv(key string) error {
	delete(s.envMap, key)
	env := make([]string, 0, len(s.env))
	for _, kv := range s.env {
		if i := strings.IndexByte(kv, '='); i > 0 && kv[:i] == key {
			continue
		}
		env = append(env, kv)
	}
	s.env = env
	return nil
}

// Stdout returns the stdout output of the last command run,
// or the empty string if no command has been run.
func (s *State) Stdout() string { return s.stdout }

// Stderr returns the stderr output of the last command run,
// or the empty string if no command has been run.
func (s *State) Stderr() string { return s.stderr }

// cleanEnv returns a copy of env with any duplicates removed in favor of
// later values and any required system variables defined.
//
// If env is nil, cleanEnv copies the environment from os.Environ().
func cleanEnv(env []string, pwd string) []string {
	// There are some funky edge-cases in this logic, especially on Windows (with
	// case-insensitive environment variables and variables with keys like "=C:").
	// Rather than duplicating exec.dedupEnv here, cheat and use exec.Cmd directly.
	cmd := &exec.Cmd{Env: env}
	cmd.Dir = pwd
	return cmd.Environ()
}

// shutdownDeadline returns the deadline bounding one teardown cascade: the
// scope's owned operations and the stuck child scopes its disposal drains
// share the same bound. Each scope disposal begins its own cascade. Zero
// means the default of five seconds.
func (s *State) shutdownDeadline() time.Time {
	bound := defaultShutdownBound
	if s.ShutdownTimeout > 0 {
		bound = s.ShutdownTimeout
	}
	return time.Now().Add(bound)
}

// lookPath is (roughly) like exec.LookPath, but it uses the script's current
// PATH to find the executable.
func (s *State) lookPath(command string) (string, error) {
	var strEqual func(string, string) bool
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		// Using GOOS as a proxy for case-insensitive file system.
		// TODO(bcmills): Remove this assumption.
		strEqual = strings.EqualFold
	} else {
		strEqual = func(a, b string) bool { return a == b }
	}

	var pathExt []string
	var searchExt bool
	var isExecutable func(os.FileInfo) bool
	if runtime.GOOS == "windows" {
		// Use the test process's PathExt instead of the script's.
		// If PathExt is set in the command's environment, cmd.Start fails with
		// "parameter is invalid". Not sure why.
		// If the command already has an extension in PathExt (like "cmd.exe")
		// don't search for other extensions (not "cmd.bat.exe").
		pathExt = strings.Split(os.Getenv("PathExt"), string(filepath.ListSeparator))
		searchExt = true
		cmdExt := filepath.Ext(command)
		for _, ext := range pathExt {
			if strEqual(cmdExt, ext) {
				searchExt = false
				break
			}
		}
		isExecutable = func(fi os.FileInfo) bool {
			return fi.Mode().IsRegular()
		}
	} else {
		isExecutable = func(fi os.FileInfo) bool {
			return fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
		}
	}

	// Plan 9 uses the lowercase variable when looking up executables.
	pathEnvName := "PATH"
	if runtime.GOOS == "plan9" {
		pathEnvName = "path"
	}
	pathEnv, _ := s.LookupEnv(pathEnvName)
	for _, dir := range strings.Split(pathEnv, string(filepath.ListSeparator)) {
		if dir == "" {
			continue
		}

		// Determine whether dir needs a trailing path separator.
		// Note: we avoid filepath.Join in this function because it cleans the
		// result: we want to preserve the exact dir prefix from the environment.
		sep := string(filepath.Separator)
		if os.IsPathSeparator(dir[len(dir)-1]) {
			sep = ""
		}

		if searchExt {
			ents, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, ent := range ents {
				for _, ext := range pathExt {
					if !ent.IsDir() && strEqual(ent.Name(), command+ext) {
						return dir + sep + ent.Name(), nil
					}
				}
			}
		} else {
			path := dir + sep + command
			if fi, err := os.Stat(path); err == nil && isExecutable(fi) {
				return path, nil
			}
		}
	}
	return "", &exec.Error{Name: command, Err: exec.ErrNotFound}
}
