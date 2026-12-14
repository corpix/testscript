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
	cmds  map[string]Cmd
	conds map[string]Cond

	mu sync.Mutex
	// If Quiet is true, Execute deletes log prints from the previous
	// section when starting a new section.
	Quiet bool

	started bool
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
	// RegexpArgs reports which arguments, if any, should be treated as regular
	// expressions. It takes as input the raw, unexpanded arguments and returns
	// the list of argument indices that will be interpreted as regular
	// expressions.
	//
	// If RegexpArgs is nil, all arguments are assumed not to be regular
	// expressions.
	RegexpArgs func(rawArgs ...string) []int

	Summary string // in the style of the Name section of a Unix 'man' page, omitting the name
	Args    string // a brief synopsis of the command's arguments (only)

	// Block, when non-empty, is a brief synopsis of the block the command
	// takes — in the style of the Args section, omitting the delimiters. A
	// command invoked with a block whose usage declares none is rejected
	// before Run. Whether a declared block is required is the handler's to
	// decide: optional blocks are legitimate.
	Block  string
	Detail []string // zero or more sentences in the style of the Description section of a Unix 'man' page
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
	Reason  string
	Skipped bool
	Stopped bool
}

// ExecuteWith executes a script with per-execution transcript settings.
func (e *Engine) ExecuteWith(
	s *State,
	file string,
	script *bufio.Reader,
	opts ExecuteOptions,
) (out Execution, err error) {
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
	// offset is the byte offset of the line being parsed: the source of
	// every location parseStmt records.
	var offset int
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
		lineOffset := offset
		offset += len(line)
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

		cmd, err := parseStmt(file, lineno, lineOffset, line)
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
			p := &blockParser{file: file, script: script, lineno: lineno, headerLine: lineno, offset: offset}
			err := p.parseHeader(cmd)
			lineno = p.lineno
			offset = p.offset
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

func (e *Engine) conditionsActive(s *State, conds []CondGuard) (bool, error) {
	for _, cond := range conds {
		var impl Cond
		prefix, suffix, ok := strings.Cut(cond.Tag, ":")
		if ok {
			impl = e.lookupCond(prefix)
			if impl == nil {
				return false, fmt.Errorf("unknown condition prefix %q", prefix)
			}
			if !impl.Usage().Prefix {
				return false, fmt.Errorf("condition %q cannot be used with a suffix", prefix)
			}
		} else {
			impl = e.lookupCond(cond.Tag)
			if impl == nil {
				return false, fmt.Errorf("unknown condition %q", cond.Tag)
			}
			if impl.Usage().Prefix {
				return false, fmt.Errorf("condition %q requires a suffix", cond.Tag)
			}
		}
		active, err := impl.Eval(s, suffix)
		if err != nil {
			return false, fmt.Errorf("evaluating condition %q: %w", cond.Tag, err)
		}
		if active == cond.Negated {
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

// dispatch executes a single parsed statement. It is the only path by which a
// command runs: statements read from a script and programmatic invocations
// both go through it, and it owns condition evaluation, command resolution,
// argument preparation, handler invocation, output handling, and result
// evaluation.
//
// The returned Result.Err is always positioned: command failures are wrapped
// in a *CommandError carrying the statement's location (if any) and expanded
// arguments; errors from condition evaluation carry the statement's location
// when it has one.
//
// Handlers run synchronously in the calling goroutine.
func (e *Engine) dispatch(s *State, st *stmt, f *frame) Result {
	if f == nil {
		// Script statements dispatch with the zero frame; every caller may
		// pass nil for it.
		f = &frame{}
	}
	// The nesting bound lives on the state, not on the frames, so it holds
	// even when a handler invokes through a frame it retained from an
	// earlier execution. The frame is released on every path, including the
	// refusal, so a derived context is never left uncanceled.
	s.invokeDepth++
	depth := s.logDepth
	if st.name != "" && s.invokeDepth > 1 {
		s.logDepth++
	}
	defer func() {
		s.logDepth = depth
		s.invokeDepth--
		f.release()
	}()
	if s.invokeDepth > maxInvokeDepth {
		return Result{Err: st.locate(internal(errors.New("command invocation nested too deeply")))}
	}
	switch {
	case st.text != "":
		s.Logf("> %s\n", strings.TrimLeft(st.text, " \t"))
	case st.name != "":
		s.Logf("> %s\n", strings.TrimSpace(st.name+" "+quoteArgs(argTexts(st.args))))
	}

	ok, err := e.conditionsActive(s, st.conds)
	if err != nil {
		return Result{Err: st.locate(internal(err))}
	}
	if !ok {
		s.Logf("[condition not met]\n")
		return Result{skipped: true}
	}

	inv := &Invocation{
		State:         s,
		Raw:           cloneArgs(st.args),
		engine:        e,
		stmt:          st,
		ctx:           s.ctx,
		sink:          f.sink,
		scope:         s.root,
		Background:    st.background,
		OperationName: st.opName,
		block:         st.body,
	}
	// The frame carries the dispatch settings: the nested execution runs
	// under the frame's context and scope, and a background statement
	// continues a forwarded reservation.
	if f.ctx != nil {
		inv.ctx = f.ctx
	}
	if f.scope != nil {
		inv.scope = f.scope
	}
	if st.background {
		// A delegated forward continues the operation the delegating
		// statement reserved; body statements reserve their own.
		inv.operation = f.operation
	}

	if st.body != nil && st.name == "" {
		// A direct block invocation executes the body's statements instead
		// of resolving a command.
		return e.runBlock(inv, st.body)
	}

	if impl := e.resolve(st.name, inv.scope); impl != nil {
		if st.body != nil && impl.Usage().Block == "" {
			// The command's declared usage does not cover a block.
			return Result{Err: st.locate(internal(errors.New("command does not accept a block")))}
		}
		// Determine which arguments the command interprets as regular
		// expressions, then expand variables in the arguments.
		var regexpArgs []int
		if usage := impl.Usage(); usage.RegexpArgs != nil {
			regexpArgs = usage.RegexpArgs(argTexts(st.args)...)
		}
		inv.Args = expandArgs(s, st.args, regexpArgs)
		// The available handlers declare the supported execution modes: an
		// unsupported mode is a usage error, rejected before the handler
		// runs — nothing a handler acquired can precede it.
		handler := impl.Handlers().Foreground
		if st.background {
			handler = impl.Handlers().Background
			if handler == nil {
				return Result{Err: inv.fail(Usage(errors.New("command cannot be run in background")))}
			}
			return e.runBackground(inv, handler, st, f)
		}
		if handler == nil {
			return Result{Err: inv.fail(Usage(errors.New("command cannot be run in foreground")))}
		}
		return inv.run(handler)
	}

	// Unknown command: expand the arguments anyway, so that the error names
	// them as the script wrote them, expanded.
	inv.Args = expandArgs(s, st.args, nil)
	return Result{Err: inv.fail(internal(errors.New("unknown command")))}
}

// runBlock executes the statements of a block body in sequence, through the
// dispatcher: each statement resolves its command and expands its arguments
// anew, against the block invocation's scope, context, and capture. The
// first failing statement ends the block with its classified outcome; a
// control outcome reaches the supervising handler, which propagates or
// handles it.
func (e *Engine) runBlock(inv *Invocation, body *Block) Result {
	for _, st := range body.stmts {
		frame := &frame{ctx: inv.ctx, scope: inv.scope, sink: inv.sink, operation: inv.operation}
		if res := e.dispatch(inv.State, st, frame); res.Err != nil {
			return res
		}
	}
	return Result{}
}

// runBackground initiates or continues a statement's background reservation,
// and one of three things happens here, all decided after the command's Run
// returns:
//
//   - the command produced a task: the reserved operation is started with
//     it, under a context derived from the initiating invocation;
//   - a delegated forward already started it: the delegating command must
//     not contribute work of its own, and the reservation is satisfied;
//   - the command failed or produced nothing: the reservation is released,
//     and a delegating command that hid the failure is rejected.
//
// The dispatch is a continuation when it comes from a delegated forward
// (frame.forward): the reserved operation is outstanding and the nested
// statement carries the reserved name. Otherwise the reservation is fresh —
// a script statement, an independent Start, or a replacement a retrying
// forward reserved under a released or lineage-discarded name. A replacement
// reserves with the original owner and links the successor, so delegation
// never moves a reservation to the dispatched scope.
//
// Initiation is synchronous in the calling goroutine.
func (e *Engine) runBackground(inv *Invocation, handler Handler, st *stmt, f *frame) Result {
	op := inv.operation
	continueReserved := f.forward && op != nil && op.pending()
	if !continueReserved {
		// A fresh reservation: no outstanding operation, or a released one
		// (a retry after a failed forward is legitimate), or an
		// independent operation under a different name.
		want := st.want
		owner := inv.scope
		if f.forward && op != nil {
			// The replacement carries the statement's intent: it keeps the
			// released reservation's name — carried by the nested statement
			// — and expectation, reserves with the original owner, and the
			// statement follows the replacement.
			want = op.want
			owner = op.scope
		}
		reserved, err := owner.reserve(st.opName, want, inv)
		if err != nil {
			return Result{Err: inv.fail(err)}
		}
		if f.forward && op != nil {
			// The replacement carries the intent: link it so the reserving
			// statement and the gates below see the intent as satisfied.
			op.setSuccessor(reserved)
		}
		op = reserved
		inv.operation = op
	} else {
		// Re-derive the execution context for this initiation: nested
		// derivations — a modifier's, for example — remain effective. The
		// reservation's own context is restored when this initiation ends
		// without starting the operation, so a retry or a fallback task does
		// not inherit the failed attempt's derivation, and the refinement's
		// deadline timer is released. A started initiation keeps the
		// refinement: the reservation context remains the delegating
		// handler's execution context for the rest of its statement.
		op.mu.Lock()
		prevCtx, prevCancel := op.ctx, op.cancel
		prevValue, prevPublished := op.value, op.published
		prevCleanups := len(op.cleanups)
		op.mu.Unlock()
		if err := op.refine(inv.ctx); err != nil {
			return Result{Err: st.locate(internal(err))}
		}
		defer func() {
			op.mu.Lock()
			if op.state != opReserved {
				// The refinement is live and carries the task: the
				// reservation context stays the delegating handler's
				// execution context. It cannot be released here — the
				// handler may still be running, and an operation can even
				// complete mid-handler through wait — but a deadline it
				// carries releases itself when it fires, like every
				// context deadline.
				//
				// A reservation that ended unstarted — lineage-discarded,
				// or canceled before initiation — was never initiated: its
				// refined context was canceled by the watcher or by the
				// cancel request, and the pre-attempt reservation context
				// is a dead end — cancel it rather than leaving a context
				// that can never be canceled again.
				if op.startedAt.IsZero() {
					prevCancel(context.Canceled)
				}
				op.mu.Unlock()
				return
			}
			// The forward failed: restore the reservation's state as it
			// was before the attempt — context, refinement timer, and
			// publication. The failed producer closed its resource on its
			// own error path, so its publication must not serve a retry or
			// a fallback; what the delegating handler published before
			// forwarding is restored untouched.
			op.clearValueLocked()
			if prevPublished {
				op.value, op.published = prevValue, true
			}
			attempt := op.cleanups[prevCleanups:]
			op.cleanups = op.cleanups[:prevCleanups]
			refined := op.cancel
			attemptCtx := op.ctx // the attempt's refined context: its values reach the attempt's cleanups
			op.ctx, op.cancel = prevCtx, prevCancel
			op.mu.Unlock()
			// Cancellation precedes the attempt's cleanups, which complete
			// before the delegating handler sees the failure.
			refined(context.Canceled)
			if cleanupErr := op.runCleanups(attemptCtx, attempt); cleanupErr != nil {
				op.mu.Lock()
				op.cleanupErr = joinErr(op.cleanupErr, cleanupErr)
				op.mu.Unlock()
			}
		}()
	}
	// The command binds the operation's context: scope disposal, lineage
	// cancellation, cancel requests, and the effective deadline reach it.
	inv.ctx = op.ctx
	// A failed forward leaves the reservation with the original statement,
	// which releases it on failure or panic. The handler can retry or fall
	// back to its own task after a failed forward.
	// Release joins the registered cleanups' failures into the returned
	// error: a cleanup that fails during initiation stays terminal, like a
	// scope cleanup failure. The release runs once: a discarded reservation
	// stays released, so a later call — the panic path's — must not release
	// again and report the recorded failure twice.
	released := false
	releaseIfOwned := func() error {
		if continueReserved || released || op.started() {
			return nil
		}
		released = true
		return op.release()
	}

	defer func() {
		// Also release on a panic through Run; the panic dominates, so the
		// cleanup failure is reported on the script log rather than joined.
		if releaseErr := releaseIfOwned(); releaseErr != nil {
			inv.State.Logf("[operation %s cleanup failed] %v\n", op.displayName(), releaseErr)
		}
	}()

	task, runErr := handler(inv)
	if task == nil {
		if runErr != nil {
			releaseErr := releaseIfOwned()
			res := Result{Err: evaluateLogged(inv, runErr)}
			if releaseErr != nil {
				res.Err = joinErr(res.Err, releaseErr)
			}
			return res
		}
		if op.satisfied() {
			// The intent is satisfied by exactly one started operation: the
			// one the forward continued, or the fresh one it reserved after
			// the handler discarded the statement's reservation. A discarded
			// reservation's own cleanup failure stays terminal: it joins the
			// statement's outcome even though the intent was satisfied.
			if releaseErr := releaseIfOwned(); releaseErr != nil {
				return Result{Err: inv.fail(releaseErr)}
			}
			return Result{}
		}
		releaseErr := releaseIfOwned()
		// The handler neither returned a task nor satisfied the reservation
		// with a forwarded operation: the background intent would silently
		// do nothing.
		err := internal(errors.New("the command discarded the background intent"))
		if releaseErr != nil {
			err = joinErr(err, releaseErr)
		}
		return Result{Err: inv.fail(err)}
	}
	if runErr != nil {
		// A handler that reports an error does not get its task initiated:
		// the underlying error is preserved for diagnostics, and the
		// classification stays terminal (D1, both modes).
		releaseErr := releaseIfOwned()
		err := internal(fmt.Errorf("command returned both a task and an error: %v", runErr))
		if releaseErr != nil {
			err = joinErr(err, releaseErr)
		}
		return Result{Err: inv.fail(err)}
	}
	if op.satisfied() {
		// A delegated forward already started the operation, or a replacement
		// did after the reservation was discarded: the delegating command
		// must not start another. A discarded, unsatisfied reservation falls
		// through, and starting a task on it is rejected by start itself.
		err := internal(errors.New("delegating command started its own operation"))
		if releaseErr := releaseIfOwned(); releaseErr != nil {
			err = joinErr(err, releaseErr)
		}
		return Result{Err: inv.fail(err)}
	}

	// Start only against a live scope: a handler that tore the execution
	// down during Run must not leave behind an operation the disposal would
	// neither cancel nor report. The owning scope is checked, not the
	// dispatched one: a forward selected a different boundary, but the
	// disposal that would cancel and report the operation is the owner's.
	if err := op.scope.live(); err != nil {
		releaseErr := releaseIfOwned()
		res := Result{Err: inv.fail(internal(err))}
		if releaseErr != nil {
			res.Err = joinErr(res.Err, releaseErr)
		}
		return res
	}
	if err := op.start(task); err != nil {
		releaseErr := releaseIfOwned()
		res := Result{Err: inv.fail(err)}
		if releaseErr != nil {
			res.Err = joinErr(res.Err, releaseErr)
		}
		return res
	}
	inv.State.Logf("[background %s started]\n", op.displayName())
	// Clear stdout and stderr, since they no longer correspond to the last
	// command executed.
	inv.State.stdout = ""
	inv.State.stderr = ""
	return Result{}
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
