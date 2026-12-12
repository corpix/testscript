// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package testscript

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

// An Engine stores the configuration for executing a set of scripts.
//
// The same Engine may execute multiple scripts concurrently.
//
// The command and condition registries are configuration: they are populated
// with [NewEngine] and [Engine.Register] before the first [Engine.Execute],
// and frozen while scripts run. Command visibility during execution is a
// concern of scopes, not of the engine registries.
type Engine struct {
	// If Quiet is true, Execute deletes log prints from the previous
	// section when starting a new section.
	Quiet bool

	mu      sync.Mutex
	started bool
	cmds    map[string]Cmd
	conds   map[string]Cond
}

// NewEngine returns an Engine configured with a basic set of commands and conditions.
func NewEngine() *Engine {
	return &Engine{
		cmds:  DefaultCmds(),
		conds: DefaultConds(),
	}
}

// Register makes cmd available under name, replacing any engine-level command
// registered under the same name. Registration is configuration: once the
// engine has started executing a script it is frozen and Register reports an
// error; command visibility during execution is a concern of scopes.
func (e *Engine) Register(name string, cmd Cmd) error {
	if cmd == nil {
		return errors.New("Register: nil command")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.checkConfigurableLocked("command"); err != nil {
		return err
	}
	if e.cmds == nil {
		e.cmds = make(map[string]Cmd)
	}
	e.cmds[name] = cmd
	return nil
}

// RegisterCond makes cond available under name, replacing any engine-level
// condition registered under the same name. Like [Engine.Register], it is
// configuration and the engine is frozen once scripts execute.
func (e *Engine) RegisterCond(name string, cond Cond) error {
	if cond == nil {
		return errors.New("RegisterCond: nil condition")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.checkConfigurableLocked("condition"); err != nil {
		return err
	}
	if e.conds == nil {
		e.conds = make(map[string]Cond)
	}
	e.conds[name] = cond
	return nil
}

// checkConfigurableLocked reports an error when the engine's configuration is
// frozen: registration is configuration, and scripts read the registries
// while executing. The caller holds e.mu, keeping the freeze decision and the
// registry update that follows it atomic.
func (e *Engine) checkConfigurableLocked(kind string) error {
	if e.started {
		return fmt.Errorf("engine is executing scripts; %s registration is configuration", kind)
	}
	return nil
}

// Lookup returns the command registered at the engine level under name.
// Commands made visible by a scope are not part of the engine registry; a
// running script resolves names through its scope chain.
func (e *Engine) Lookup(name string) (Cmd, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cmd, ok := e.cmds[name]
	return cmd, ok
}

// lookupCmd is Lookup without the exported-doc burden.
func (e *Engine) lookupCmd(name string) Cmd {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cmds[name]
}

func (e *Engine) lookupCond(name string) Cond {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.conds[name]
}

func (e *Engine) hasConds() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.conds) > 0
}

// cmdNames returns the engine-level command names in sorted order.
func (e *Engine) cmdNames() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	names := make([]string, 0, len(e.cmds))
	for name := range e.cmds {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// condNames returns the engine-level condition names in sorted order.
func (e *Engine) condNames() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	names := make([]string, 0, len(e.conds))
	for name := range e.conds {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// A Handler executes one invocation of a command in one execution mode.
//
// If the command produces output or initiates a background operation, the
// handler returns a Task that will be run to obtain the result of the command
// and update the engine's stdout and stderr buffers.
//
// A handler may inspect and modify the invocation's State. A returned Task
// that runs in the background must capture everything it needs in the handler
// and must not access the interpreter state from its goroutine.
//
// A handler may retain and access the invocation's arguments until the Task
// has returned; it must not modify them.
type Handler func(*Invocation) (Task, error)

// Handlers declares the execution modes a command supports. An absent
// handler means the command does not support that mode: a statement or nested
// call in that mode is rejected with a usage error before the command runs.
type Handlers struct {
	// Foreground serves foreground statements: it runs synchronously in the
	// calling goroutine, and a returned Task runs there too.
	Foreground Handler

	// Background serves background statements and the targets of
	// [Invocation.Start] and [Invocation.Forward]. A returned Task
	// initiates the reserved operation; a nil Task succeeds only when the
	// reservation is satisfied by a forwarded operation.
	Background Handler
}

// Both declares one handler for both execution modes.
func Both(run Handler) Handlers {
	return Handlers{Foreground: run, Background: run}
}

// Inline adapts a handler that answers without a task.
func Inline(run func(*Invocation) error) Handler {
	return func(inv *Invocation) (Task, error) { return nil, run(inv) }
}

// A Cmd is a command that is available to a script.
type Cmd interface {
	// Handlers reports the handlers for the command's execution modes. An
	// absent handler means the command does not support that mode.
	Handlers() Handlers

	// Usage returns the usage for the command, which the caller must not modify.
	Usage() *CmdUsage
}

// A Task is the asynchronous body of a command: the engine runs it —
// synchronously in the calling goroutine for a foreground command, in a
// goroutine for a background command — with the context governing the
// execution, and routes its output. Tasks honor that context and report
// their outcome by returning. A task that may run in the background must
// capture what it needs in Cmd.Run and keep interpreter state access on the
// script goroutine.
type Task func(ctx context.Context) (stdout, stderr string, err error)

// A CmdUsage describes the usage of a Cmd, independent of its name
// (which can change based on its registration).
type CmdUsage struct {
	Summary string   // in the style of the Name section of a Unix 'man' page, omitting the name
	Args    string   // a brief synopsis of the command's arguments (only)
	Detail  []string // zero or more sentences in the style of the Description section of a Unix 'man' page

	// RegexpArgs reports which arguments, if any, should be treated as regular
	// expressions. It takes as input the raw, unexpanded arguments and returns
	// the list of argument indices that will be interpreted as regular
	// expressions.
	//
	// If RegexpArgs is nil, all arguments are assumed not to be regular
	// expressions.
	RegexpArgs func(rawArgs ...string) []int

	// Block, when non-empty, is a brief synopsis of the block the command
	// takes — in the style of the Args section, omitting the delimiters. A
	// command invoked with a block whose usage declares none is rejected
	// before Run. Whether a declared block is required is the handler's to
	// decide: optional blocks are legitimate.
	Block string
}

// A Cond is a condition deciding whether a command should be run.
type Cond interface {
	// Eval reports whether the condition applies to the given State.
	//
	// If the condition's usage reports that it is a prefix,
	// the condition must be used with a suffix.
	// Otherwise, the passed-in suffix argument is always the empty string.
	Eval(s *State, suffix string) (bool, error)

	// Usage returns the usage for the condition, which the caller must not modify.
	Usage() *CondUsage
}

// A CondUsage describes the usage of a Cond, independent of its name
// (which can change based on its registration).
type CondUsage struct {
	Summary string // a single-line summary of when the condition is true

	// If Prefix is true, the condition is a prefix and requires a
	// colon-separated suffix (like "[GOOS:linux]" for the "GOOS" condition).
	// The suffix may be the empty string (like "[prefix:]").
	Prefix bool
}

// Execute reads and executes script, writing the output to log.
//
// Execute stops and returns an error at the first command that does not succeed.
// The returned error's text begins with "file:line: ".
//
// If the script runs to completion or ends by a 'stop' command,
// Execute returns nil.
//
// Execute does not stop background commands started by the script
// before returning. To stop those, use [State.CloseAndWait] or the
// [Wait] command.
func (e *Engine) Execute(s *State, file string, script *bufio.Reader, log io.Writer) error {
	_, err := e.ExecuteWith(s, file, script, ExecuteOptions{Log: log, quietSections: e.Quiet})
	return err
}

// ExecuteOptions controls transcript delivery for one execution.
type ExecuteOptions struct {
	// Log receives the transcript, or nil to discard it.
	Log io.Writer

	// FailuresOnly suppresses the transcript of successful sections.
	FailuresOnly  bool
	quietSections bool
}

// Execution describes a successful script's control outcome.
type Execution struct {
	Skipped bool
	Stopped bool
	Reason  string
}

// ExecuteWith executes a script with per-execution transcript settings.
func (e *Engine) ExecuteWith(s *State, file string, script *bufio.Reader, opts ExecuteOptions) (out Execution, err error) {
	e.mu.Lock()
	e.started = true
	e.mu.Unlock()
	s.root.engine = e
	// Teardown is a host transition that happens after Execute returns;
	// mark the execution active so a premature CloseAndWait is rejected.
	s.executing = true
	defer func() { s.executing = false }()

	log := opts.Log
	if log == nil {
		log = io.Discard
	}
	if !opts.FailuresOnly && !opts.quietSections {
		s.logWriter = log
	}
	endSection := func(ok bool) error {
		if s.logErr != nil {
			// A transcript write failed: report it once, discard what could
			// not be rendered, and stop writing for the rest of the run.
			err := s.logErr
			s.logErr = nil
			s.log.Reset()
			return err
		}
		if ok && (opts.FailuresOnly || opts.quietSections) {
			s.log.Reset()
			return nil
		}
		return s.flushLog(log)
	}
	var sawStatement, ranStatement bool

	var lineno int
	lineErr := func(err error) error {
		if errors.As(err, new(*CommandError)) {
			return err
		}
		return fmt.Errorf("%s:%d: %w", file, lineno, err)
	}

	// In case of failure or panic, flush any pending logs for the section.
	defer func() {
		defer func() { s.logWriter, s.logErr = nil, nil }()
		if sErr := endSection(false); sErr != nil {
			err = joinErr(err, lineErr(sErr))
		}
	}()
	if s.logWriter != nil {
		s.logErr = s.flushLog(log)
	}

	for {
		if err := s.ctx.Err(); err != nil {
			// This error wasn't produced by any particular command,
			// so don't wrap it in a CommandError.
			return out, lineErr(err)
		}

		line, err := script.ReadString('\n')
		if err == io.EOF {
			if line == "" {
				break // Reached the end of the script.
			}
			// If the script doesn't end in a newline, interpret the final line.
		} else if err != nil {
			return out, lineErr(err)
		}
		line = strings.TrimSuffix(line, "\n")
		lineno++

		// The comment character "#" at the start of the line delimits a section of
		// the script.
		if strings.HasPrefix(line, "#") {
			// If there was a previous section, the fact that we are starting a new
			// one implies the success of the previous one.
			//
			// At the start of the script, the state may also contain accumulated logs
			// from commands executed on the State outside of the engine in order to
			// set it up; flush those logs too.
			if err := endSection(true); err != nil {
				return out, lineErr(err)
			}

			if opts.quietSections {
				if _, err := fmt.Fprintln(log, line); err != nil {
					return out, lineErr(err)
				}
			} else {
				s.Logf("%s\n", line)
			}
			continue
		}

		cmd, err := parseStmt(file, lineno, line)
		if err == errEndBlock {
			// A bare `end` with no open block: report the line.
			return out, lineErr(err)
		}
		if cmd == nil && err == nil {
			continue // Ignore blank lines.
		}
		if err != nil {
			s.Logf("> %s\n", line)
			return out, lineErr(err)
		}

		// A block header reads ahead through its matching `end`; the
		// statements in between are the command's body, parsed once and
		// executed by the command's handler.
		if cmd.opensBlock {
			p := &blockParser{file: file, script: script, lineno: lineno, headerLine: lineno}
			err := p.parseHeader(cmd)
			lineno = p.lineno
			if err != nil {
				s.Logf("> %s\n", line)
				return out, lineErr(err)
			}
		}

		// Run the command. Errors returned by dispatch are already
		// positioned, so they are not wrapped again here.
		res := e.dispatch(s, cmd, &frame{})
		sawStatement = true
		ranStatement = ranStatement || !res.skipped
		if res.Err != nil {
			err := res.Err
			var stop stopError
			if errors.As(err, &stop) && isControlStop(err) {
				// A pure stop ends the script cleanly. An error that carries
				// a stop together with any other failure — a cleanup failure,
				// for one — is not pure and fails the script with both
				// outcomes preserved.
				s.Logf("%v\n", stop)
				out.Stopped, out.Reason = true, stop.msg
				break
			}
			return out, err
		}
	}

	if err := endSection(true); err != nil {
		return out, lineErr(err)
	}
	out.Skipped = sawStatement && !ranStatement
	return out, nil
}

func (e *Engine) conditionsActive(s *State, conds []condition) (bool, error) {
	for _, cond := range conds {
		var impl Cond
		prefix, suffix, ok := strings.Cut(cond.tag, ":")
		if ok {
			impl = e.lookupCond(prefix)
			if impl == nil {
				return false, fmt.Errorf("unknown condition prefix %q", prefix)
			}
			if !impl.Usage().Prefix {
				return false, fmt.Errorf("condition %q cannot be used with a suffix", prefix)
			}
		} else {
			impl = e.lookupCond(cond.tag)
			if impl == nil {
				return false, fmt.Errorf("unknown condition %q", cond.tag)
			}
			if impl.Usage().Prefix {
				return false, fmt.Errorf("condition %q requires a suffix", cond.tag)
			}
		}
		active, err := impl.Eval(s, suffix)

		if err != nil {
			return false, fmt.Errorf("evaluating condition %q: %w", cond.tag, err)
		}
		if active != cond.want {
			return false, nil
		}
	}

	return true, nil
}

// ListCmds prints to w a list of the named commands,
// annotating each with its arguments and a short usage summary.
// If verbose is true, ListCmds prints full details for each command.
//
// Each of the name arguments should be a command name.
// If no names are passed as arguments, ListCmds lists all the
// commands registered in e.
func (e *Engine) ListCmds(w io.Writer, verbose bool, names ...string) error {
	if names == nil {
		names = e.cmdNames()
	}
	return e.listCmds(w, verbose, e.lookupCmd, names)
}

// listCmds renders commands resolved through lookup, so callers can list
// effective scope bindings instead of the engine registry.
func (e *Engine) listCmds(w io.Writer, verbose bool, lookup func(string) Cmd, names []string) error {
	for _, name := range names {
		cmd := lookup(name)
		if cmd == nil {
			return fmt.Errorf("unknown command %q", name)
		}
		usage := cmd.Usage()

		suffix := ""
		if cmd.Handlers().Background != nil {
			suffix = " [&]"
		}
		if usage.Block != "" {
			suffix += " do " + usage.Block + " end"
		}

		_, err := fmt.Fprintf(w, "%s %s%s\n\t%s\n", name, usage.Args, suffix, usage.Summary)
		if err != nil {
			return err
		}

		if verbose {
			if _, err := io.WriteString(w, "\n"); err != nil {
				return err
			}
			for _, line := range usage.Detail {
				if err := wrapLine(w, line, 60, "\t"); err != nil {
					return err
				}
			}
			if _, err := io.WriteString(w, "\n"); err != nil {
				return err
			}
		}
	}

	return nil
}

func wrapLine(w io.Writer, line string, cols int, indent string) error {
	line = strings.TrimLeft(line, " ")
	for len(line) > cols {
		bestSpace := -1
		for i, r := range line {
			if r == ' ' {
				if i <= cols || bestSpace < 0 {
					bestSpace = i
				}
				if i > cols {
					break
				}
			}
		}
		if bestSpace < 0 {
			break
		}

		if _, err := fmt.Fprintf(w, "%s%s\n", indent, line[:bestSpace]); err != nil {
			return err
		}
		line = line[bestSpace+1:]
	}

	_, err := fmt.Fprintf(w, "%s%s\n", indent, line)
	return err
}

// ListConds prints to w a list of conditions, one per line,
// annotating each with a description and whether the condition
// is true in the state s (if s is non-nil).
//
// Each of the tag arguments should be a condition string of
// the form "name" or "name:suffix". If no tags are passed as
// arguments, ListConds lists all conditions registered in
// the engine e.
func (e *Engine) ListConds(w io.Writer, s *State, tags ...string) error {
	if tags == nil {
		tags = e.condNames()
	}

	for _, tag := range tags {
		if prefix, suffix, ok := strings.Cut(tag, ":"); ok {
			cond := e.lookupCond(prefix)
			if cond == nil {
				return fmt.Errorf("unknown condition prefix %q", prefix)
			}
			usage := cond.Usage()
			if !usage.Prefix {
				return fmt.Errorf("condition %q cannot be used with a suffix", prefix)
			}

			activeStr := ""
			if s != nil {
				if active, _ := cond.Eval(s, suffix); active {
					activeStr = " (active)"
				}
			}
			_, err := fmt.Fprintf(w, "[%s]%s\n\t%s\n", tag, activeStr, usage.Summary)
			if err != nil {
				return err
			}
			continue
		}

		cond := e.lookupCond(tag)
		if cond == nil {
			return fmt.Errorf("unknown condition %q", tag)
		}
		var err error
		usage := cond.Usage()
		if usage.Prefix {
			_, err = fmt.Fprintf(w, "[%s:*]\n\t%s\n", tag, usage.Summary)
		} else {
			activeStr := ""
			if s != nil {
				if ok, _ := cond.Eval(s, ""); ok {
					activeStr = " (active)"
				}
			}
			_, err = fmt.Fprintf(w, "[%s]%s\n\t%s\n", tag, activeStr, usage.Summary)
		}
		if err != nil {
			return err
		}
	}

	return nil
}
