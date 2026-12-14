package testscript

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.tatikoma.dev/corpix/testscript/internal/diff"
)

// DefaultCmds returns a set of broadly useful script commands.
//
// Run the 'help' command within a script engine to view a list of the available
// commands.
func DefaultCmds() map[string]Cmd {
	return map[string]Cmd{
		"cancel":  Cancel(),
		"capture": Capture(),
		"cat":     Cat(),
		"cd":      Cd(),
		"chmod":   Chmod(),
		"cmp":     Cmp(),
		"cmpenv":  Cmpenv(),
		"cp":      Cp(),
		"echo":    Echo(),
		"env":     Env(),
		"exec": Exec(
			func(cmd *exec.Cmd) error { return cmd.Process.Signal(os.Interrupt) },
			100*time.Millisecond,
		), // arbitrary grace period
		"exists":  Exists(),
		"grep":    Grep(),
		"help":    Help(),
		"iter":    Iter(),
		"match":   Match(),
		"mkdir":   Mkdir(),
		"mv":      Mv(),
		"rm":      Rm(),
		"replace": Replace(),
		"sleep":   Sleep(),
		"stderr":  Stderr(),
		"stdout":  Stdout(),
		"stop":    Stop(),
		"symlink": Symlink(),
		"wait":    Wait(),
		"with":    With(),
	}
}

// Command returns a new Cmd with a Usage method that returns a copy of the
// given CmdUsage and the given handlers for its execution modes.
func Command(usage CmdUsage, handlers Handlers) Cmd {
	return &funcCmd{
		usage:    usage,
		handlers: handlers,
	}
}

// A funcCmd implements Cmd using a function value.
type funcCmd struct {
	handlers Handlers
	usage    CmdUsage
}

func (c *funcCmd) Handlers() Handlers { return c.handlers }

func (c *funcCmd) Usage() *CmdUsage { return &c.usage }

// firstNonFlag returns a slice containing the index of the first argument in
// rawArgs that is not a flag, or nil if all arguments are flags.
func firstNonFlag(rawArgs ...string) []int {
	for i, arg := range rawArgs {
		if !strings.HasPrefix(arg, "-") {
			return []int{i}
		}
		if arg == "--" {
			return []int{i + 1}
		}
	}
	return nil
}

// validateEnvName rejects names the built-in commands may not assign to:
// the ordinary environment-variable rules, which also keeps the ':' and '/'
// pseudo-variables out of reach.
func validateEnvName(name string) error {
	if name == "" {
		return Usage(errors.New("empty variable name"))
	}
	for i, r := range name {
		switch {
		case r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return Usage(fmt.Errorf("invalid variable name %q", name))
		}
	}
	return nil
}

// Capture stores the captured output in an environment variable.
//
// The default source is the captured stdout; --stderr selects the captured
// stderr. Without --raw, exactly one trailing newline is removed from the
// captured text; --raw keeps it unchanged. Capture observes the output
// without consuming or replacing it, so the same output can be captured
// repeatedly.
func Capture() Cmd {
	return Command(
		CmdUsage{
			Summary: "store the captured output in an environment variable",
			Args:    "[--stderr] [--raw] NAME",
			Detail: []string{
				"The captured stdout — or the captured stderr with --stderr — is assigned to the environment variable NAME, indistinguishable from a value assigned with 'env NAME=value': statements expand it, subprocesses inherit it, and it obeys the ordinary environment lifetime rules.",
				"Without --raw, exactly one trailing newline is removed from the captured text; --raw keeps the text as captured. All other bytes are preserved.",
				"Capture observes the output without consuming or replacing it: neither captured stream changes, and the same output can be captured repeatedly.",
				"A captured value containing a NUL byte is an operation failure and leaves NAME unchanged, because such a value cannot be passed to a subprocess.",
				"The command cannot run in the background.",
			},
		}, Handlers{Foreground: Inline(func(inv *Invocation) error {
			var stderr, raw bool
			args := inv.Args
			for len(args) > 0 && strings.HasPrefix(args[0], "-") {
				switch args[0] {
				case "--stderr":
					if stderr {
						return Usage(errors.New("repeated --stderr"))
					}
					stderr = true
				case "--raw":
					if raw {
						return Usage(errors.New("repeated --raw"))
					}
					raw = true
				default:
					return Usage(fmt.Errorf("unknown option %q", args[0]))
				}
				args = args[1:]
			}
			if len(args) != 1 {
				return ErrUsage
			}
			name := args[0]
			if err := validateEnvName(name); err != nil {
				return err
			}
			value := inv.State.Stdout()
			if stderr {
				value = inv.State.Stderr()
			}
			if !raw {
				value = strings.TrimSuffix(value, "\n")
			}
			if strings.IndexByte(value, 0) >= 0 {
				return OperationFailed(fmt.Errorf("captured value for %s contains a NUL byte", name))
			}
			return inv.State.Setenv(name, value)
		})})
}

// Cat writes the concatenated contents of the named file(s) to the script's
// stdout buffer.
func Cat() Cmd {
	return Command(
		CmdUsage{
			Summary: "concatenate files and print to the script's stdout buffer",
			Args:    "files...",
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			if len(args) == 0 {
				return nil, ErrUsage
			}

			paths := make([]string, 0, len(args))
			for _, arg := range args {
				paths = append(paths, s.Path(arg))
			}

			var buf strings.Builder
			errc := make(chan error, 1)
			go func() {
				for _, p := range paths {
					b, err := os.ReadFile(p)
					buf.Write(b)
					if err != nil {
						errc <- OperationFailed(err)
						return
					}
				}
				errc <- nil
			}()

			return func(context.Context) (string, string, error) {
				err := <-errc
				return buf.String(), "", err
			}, nil
		}})
}

// Cd changes the current working directory.
func Cd() Cmd {
	return Command(
		CmdUsage{
			Summary: "change the working directory",
			Args:    "dir",
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			if len(args) != 1 {
				return nil, ErrUsage
			}
			return nil, OperationFailed(s.Chdir(args[0]))
		}})
}

// Chmod changes the permissions of a file or a directory..
func Chmod() Cmd {
	return Command(
		CmdUsage{
			Summary: "change file mode bits",
			Args:    "perm paths...",
			Detail: []string{
				"Changes the permissions of the named files or directories to be equal to perm.",
				"Only numerical permissions are supported.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			if len(args) < 2 {
				return nil, ErrUsage
			}

			perm, err := strconv.ParseUint(args[0], 0, 32)
			if err != nil || perm&uint64(fs.ModePerm) != perm {
				return nil, Usage(fmt.Errorf("invalid mode: %s", args[0]))
			}

			for _, arg := range args[1:] {
				err := os.Chmod(s.Path(arg), fs.FileMode(perm))
				if err != nil {
					return nil, OperationFailed(err)
				}
			}
			return nil, nil
		}})
}

// Cmp compares the contents of two files, or the contents of either the
// "stdout" or "stderr" buffer and a file, returning a non-nil error if the
// contents differ.
func Cmp() Cmd {
	return Command(
		CmdUsage{
			Args:    "[-q] file1 file2",
			Summary: "compare files for differences",
			Detail: []string{
				"By convention, file1 is the actual data and file2 is the expected data.",
				"The command succeeds if the file contents are identical.",
				"File1 can be 'stdout' or 'stderr' to compare the stdout or stderr buffer from the most recent command.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			return nil, doCompare(s, false, args...)
		}})
}

// Cmpenv is like Compare, but also performs environment substitutions
// on the contents of both arguments.
func Cmpenv() Cmd {
	return Command(
		CmdUsage{
			Args:    "[-q] file1 file2",
			Summary: "compare files for differences, with environment expansion",
			Detail: []string{
				"By convention, file1 is the actual data and file2 is the expected data.",
				"The command succeeds if the file contents are identical after substituting variables from the script environment.",
				"File1 can be 'stdout' or 'stderr' to compare the script's stdout or stderr buffer.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			return nil, doCompare(s, true, args...)
		}})
}

func doCompare(s *State, env bool, args ...string) error {
	quiet := false
	if len(args) > 0 && args[0] == "-q" {
		quiet = true
		args = args[1:]
	}
	if len(args) != 2 {
		return ErrUsage
	}

	name1, name2 := args[0], args[1]
	var text1, text2 string
	switch name1 {
	case "stdout":
		text1 = s.Stdout()
	case "stderr":
		text1 = s.Stderr()
	default:
		data, err := os.ReadFile(s.Path(name1))
		if err != nil {
			return OperationFailed(err)
		}
		text1 = string(data)
	}

	data, err := os.ReadFile(s.Path(name2))
	if err != nil {
		return OperationFailed(err)
	}
	text2 = string(data)

	if env {
		text1 = s.ExpandEnv(text1, false)
		text2 = s.ExpandEnv(text2, false)
	}

	if text1 != text2 {
		if !quiet {
			diffText := diff.Diff(name1, []byte(text1), name2, []byte(text2))
			s.Logf("%s\n", diffText)
		}
		return Assertion(fmt.Errorf("%s and %s differ", name1, name2))
	}
	return nil
}

// Cp copies one or more files to a new location.
func Cp() Cmd {
	return Command(
		CmdUsage{
			Summary: "copy files to a target file or directory",
			Args:    "src... dst",
			Detail: []string{
				"src can include 'stdout' or 'stderr' to copy from the script's stdout or stderr buffer.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			if len(args) < 2 {
				return nil, ErrUsage
			}

			dst := s.Path(args[len(args)-1])
			info, err := os.Stat(dst)
			dstDir := err == nil && info.IsDir()
			if len(args) > 2 && !dstDir {
				return nil, Usage(&fs.PathError{Op: "cp", Path: dst, Err: errors.New("destination is not a directory")})
			}

			for _, arg := range args[:len(args)-1] {
				var (
					src  string
					data []byte
					mode fs.FileMode
				)
				switch arg {
				case "stdout":
					src = arg
					data = []byte(s.Stdout())
					mode = 0o666
				case "stderr":
					src = arg
					data = []byte(s.Stderr())
					mode = 0o666
				default:
					src = s.Path(arg)
					info, err := os.Stat(src)
					if err != nil {
						return nil, OperationFailed(err)
					}
					mode = info.Mode() & 0o777
					data, err = os.ReadFile(src)
					if err != nil {
						return nil, OperationFailed(err)
					}
				}
				targ := dst
				if dstDir {
					targ = filepath.Join(dst, filepath.Base(src))
				}
				err := os.WriteFile(targ, data, mode)
				if err != nil {
					return nil, OperationFailed(err)
				}
			}

			return nil, nil
		}})
}

// Echo writes its arguments to stdout, followed by a newline.
func Echo() Cmd {
	return Command(
		CmdUsage{
			Summary: "display a line of text",
			Args:    "string...",
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			args := inv.Args
			var buf strings.Builder
			for i, arg := range args {
				if i > 0 {
					buf.WriteString(" ")
				}
				buf.WriteString(arg)
			}
			buf.WriteString("\n")
			out := buf.String()
			return func(context.Context) (string, string, error) {
				return out, "", nil
			}, nil
		}})
}

// Env sets or logs the values of environment variables.
//
// With no arguments, Env reports all variables in the environment.
// "key=value" arguments set variables, and arguments without "="
// cause the corresponding value to be printed to the stdout buffer.
func Env() Cmd {
	return Command(
		CmdUsage{
			Summary: "set or log the values of environment variables",
			Args:    "[key[=value]...]",
			Detail: []string{
				"With no arguments, print the script environment to the log.",
				"Otherwise, add the listed key=value pairs to the environment or print the listed keys.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			out := new(strings.Builder)
			if len(args) == 0 {
				for _, kv := range s.env {
					fmt.Fprintf(out, "%s\n", kv)
				}
			} else {
				for _, env := range args {
					i := strings.Index(env, "=")
					if i < 0 {
						// Display value instead of setting it.
						fmt.Fprintf(out, "%s=%s\n", env, s.envMap[env])
						continue
					}
					if err := s.Setenv(env[:i], env[i+1:]); err != nil {
						return nil, err
					}
				}
			}
			if out.Len() > 0 || len(args) == 0 {
				out := out.String()
				return func(context.Context) (string, string, error) {
					return out, "", nil
				}, nil
			}
			return nil, nil
		}})
}

// Exec runs an arbitrary executable as a subprocess.
//
// When the Script's context is canceled, Exec sends the interrupt signal, then
// waits for up to the given delay for the subprocess to flush output before
// terminating it with os.Kill.
func Exec(cancel func(*exec.Cmd) error, waitDelay time.Duration) Cmd {
	return Command(
		CmdUsage{
			Summary: "run an executable program with arguments",
			Args:    "program [args...]",
			Detail: []string{
				"Note that 'exec' does not terminate the script (unlike Unix shells).",
			},
		}, Both(func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			if len(args) < 1 {
				return nil, ErrUsage
			}

			// Use the script's PATH to look up the command (if it does not contain a separator)
			// instead of the test process's PATH (see lookPath).
			// Don't use filepath.Clean, since that changes "./foo" to "foo".
			name := filepath.FromSlash(args[0])
			path := name
			if !strings.Contains(name, string(filepath.Separator)) {
				var err error
				path, err = s.lookPath(name)
				if err != nil {
					return nil, err
				}
			}

			return startCommand(inv, subprocess{
				name:      name,
				path:      path,
				args:      args[1:],
				cancel:    cancel,
				waitDelay: waitDelay,
			})
		}))
}

// subprocess describes one program execution: the resolved name and path,
// the argument list, and the cancellation policy.
type subprocess struct {
	cancel    func(*exec.Cmd) error
	name      string
	path      string
	args      []string
	waitDelay time.Duration
}

func startCommand(inv *Invocation, p subprocess) (Task, error) {
	var (
		cmd                  *exec.Cmd
		stdoutBuf, stderrBuf strings.Builder
	)
	for {
		cmd = exec.CommandContext(inv.Context(), p.path, p.args...)
		if p.cancel == nil {
			cmd.Cancel = nil
		} else {
			cmd.Cancel = func() error { return p.cancel(cmd) }
		}
		cmd.WaitDelay = p.waitDelay
		cmd.Args[0] = p.name
		cmd.Dir = inv.State.Getwd()
		cmd.Env = inv.State.env
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
		err := cmd.Start()
		if err == nil {
			break
		}
		if isETXTBSY(err) {
			// If the script (or its host process) just wrote the executable we're
			// trying to run, a fork+exec in another thread may be holding open the FD
			// that we used to write the executable (see https://go.dev/issue/22315).
			// Since the descriptor should have CLOEXEC set, the problem should
			// resolve as soon as the forked child reaches its exec call.
			// Keep retrying until that happens.
		} else {
			return nil, err
		}
	}

	return func(context.Context) (string, string, error) {
		err := OperationFailed(cmd.Wait())
		return stdoutBuf.String(), stderrBuf.String(), err
	}, nil
}

// Exists checks that the named file(s) exist.
func Exists() Cmd {
	return Command(
		CmdUsage{
			Summary: "check that files exist",
			Args:    "[-readonly] [-exec] file...",
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			var readonly, exec bool
		loop:
			for len(args) > 0 {
				switch args[0] {
				case "-readonly":
					readonly = true
					args = args[1:]
				case "-exec":
					exec = true
					args = args[1:]
				default:
					break loop
				}
			}
			if len(args) == 0 {
				return nil, ErrUsage
			}

			for _, file := range args {
				file = s.Path(file)
				info, err := os.Stat(file)
				if err != nil {
					return nil, Assertion(err)
				}
				if readonly && info.Mode()&0o222 != 0 {
					return nil, Assertion(fmt.Errorf("%s exists but is writable", file))
				}
				if exec && runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
					return nil, Assertion(fmt.Errorf("%s exists but is not executable", file))
				}
			}

			return nil, nil
		}})
}

// Grep checks that file content matches a regexp.
// Like stdout/stderr and unlike Unix grep, it accepts Go regexp syntax.
//
// Grep does not modify the State's stdout or stderr buffers.
// (Its output goes to the script log, not stdout.)
func Grep() Cmd {
	return Command(
		CmdUsage{
			Summary: "find lines in a file that match a pattern",
			Args:    matchUsage + " file",
			Detail: []string{
				"The command succeeds if at least one match (or the exact count, if given) is found.",
				"The -q flag suppresses printing of matches.",
			},
			RegexpArgs: firstNonFlag,
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			return nil, match(s, args, "", "grep")
		}})
}

const matchUsage = "[-count=N] [-q] 'pattern'"

// match implements the Grep, Stdout, and Stderr commands.
func match(s *State, args []string, text, name string) error {
	n := 0
	if len(args) >= 1 && strings.HasPrefix(args[0], "-count=") {
		var err error
		n, err = strconv.Atoi(args[0][len("-count="):])
		if err != nil {
			return Usage(fmt.Errorf("bad -count=: %v", err))
		}
		if n < 1 {
			return Usage(errors.New("bad -count=: must be at least 1"))
		}
		args = args[1:]
	}
	quiet := false
	if len(args) >= 1 && args[0] == "-q" {
		quiet = true
		args = args[1:]
	}

	isGrep := name == "grep"

	wantArgs := 1
	if isGrep {
		wantArgs = 2
	}
	if len(args) != wantArgs {
		return ErrUsage
	}

	pattern := `(?m)` + args[0]
	re, err := regexp.Compile(pattern)
	if err != nil {
		return Usage(err)
	}

	if isGrep {
		name = args[1] // for error messages
		data, err := os.ReadFile(s.Path(args[1]))
		if err != nil {
			return OperationFailed(err)
		}
		text = string(data)
	}

	if n > 0 {
		count := len(re.FindAllString(text, -1))
		if count != n {
			return Assertion(fmt.Errorf("found %d matches for %#q in %s", count, pattern, name))
		}
		return nil
	}

	if !re.MatchString(text) {
		return Assertion(fmt.Errorf("no match for %#q in %s", pattern, name))
	}

	if !quiet {
		// Print the lines containing the match.
		loc := re.FindStringIndex(text)
		for loc[0] > 0 && text[loc[0]-1] != '\n' {
			loc[0]--
		}
		for loc[1] < len(text) && text[loc[1]] != '\n' {
			loc[1]++
		}
		lines := strings.TrimSuffix(text[loc[0]:loc[1]], "\n")
		s.Logf("matched: %s\n", lines)
	}
	return nil
}

// Help writes command documentation to the script log.
func Help() Cmd {
	return Command(
		CmdUsage{
			Summary: "log help text for commands and conditions",
			Args:    "[-v] name...",
			Detail: []string{
				"To display help for a specific condition, enclose it in brackets: 'help [amd64]'.",
				"To display complete documentation when listing all commands, pass the -v flag.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			if inv.engine == nil {
				return nil, internal(errors.New("no engine configured"))
			}

			verbose := false
			if len(args) > 0 {
				verbose = true
				if args[0] == "-v" {
					args = args[1:]
				}
			}

			var cmds, conds []string
			for _, arg := range args {
				if strings.HasPrefix(arg, "[") && strings.HasSuffix(arg, "]") {
					conds = append(conds, arg[1:len(arg)-1])
				} else {
					cmds = append(cmds, arg)
				}
			}

			out := new(strings.Builder)

			if len(conds) > 0 || (len(args) == 0 && inv.engine.hasConds()) {
				if conds == nil {
					out.WriteString("conditions:\n\n")
				}
				if err := inv.engine.ListConds(out, s, conds...); err != nil {
					return nil, Usage(err)
				}
			}

			if len(cmds) > 0 || len(args) == 0 {
				if len(args) == 0 {
					out.WriteString("\ncommands:\n\n")
				}
				// resolve through the invocation's scope chain, so help
				// describes the bindings this invocation actually sees
				resolve := func(name string) Cmd {
					return inv.engine.resolve(name, inv.scope)
				}
				names := cmds
				switch {
				case names != nil:
				case inv.scope != nil:
					names = inv.scope.Names()
				default:
					names = inv.engine.cmdNames()
				}
				if err := inv.engine.listCmds(out, verbose, resolve, names); err != nil {
					return nil, Usage(err)
				}
			}

			listing := out.String()
			return func(context.Context) (string, string, error) {
				return listing, "", nil
			}, nil
		}})
}

// Iter runs a block once per value produced by an iteration source.
//
//	iter values NAME [VALUE...] do
//	    ...
//	end
//
//	iter lines NAME do
//	    ...
//	end
//
// The values source iterates its arguments, each one value; the lines source
// iterates the lines of the captured stdout. For every value, NAME is
// temporarily bound and the block executes once, in order; a failing block
// stops the iteration and reports its outcome.
func Iter() Cmd {
	return Command(
		CmdUsage{
			Summary: "run a block once per iteration value",
			Args:    "values NAME [VALUE...] | lines NAME",
			Block:   "<action...>",
			Detail: []string{
				"The values source iterates the arguments that follow the variable name, each argument exactly one value, in the given order. The arguments are expanded once, before the iteration begins; changes to the environment during the iteration do not change the remaining values.",
				"The lines source reads the captured stdout once, before the first iteration, and visits its lines. The line delimiter is LF; a trailing delimiter does not add a final empty value, and every other byte — spaces, empty lines, CR — is preserved, with no line-length limit.",
				"A value containing a NUL byte is an operation failure, rejected before any iteration runs, so invalid input cannot result in partially executed blocks.",
				"NAME is an ordinary environment variable, temporarily bound for the duration of the invocation: statements expand it and subprocesses inherit it. When the iterator exits — on success, failure, cancellation, or panic — its exact previous state is restored, and an originally absent variable becomes absent again. An assignment to NAME inside the block lasts for the current iteration.",
				"An empty sequence — no values, or empty captured stdout — is a successful invocation whose block never executes.",
				"Iterators nest, including on the same name. The block executes in the current scope: commands bound in enclosing scopes stay available, other environment mutations persist, and background operations started inside it keep their ordinary owners. The iterator emits no output of its own.",
				"The command cannot run in the background.",
			},
		}, Handlers{Foreground: Inline(func(inv *Invocation) error {
			args := inv.Args
			if len(args) < 2 {
				return ErrUsage
			}
			var source func() (iter.Seq[string], error)
			switch args[0] {
			case "values":
				source = func() (iter.Seq[string], error) {
					return iterValues(args[1], args[2:])
				}
			case "lines":
				if len(args) > 2 {
					return ErrUsage
				}
				stdout := inv.State.Stdout()
				source = func() (iter.Seq[string], error) {
					return iterLines(args[1], stdout)
				}
			default:
				return Usage(fmt.Errorf("unknown iteration source %q", args[0]))
			}
			name := args[1]
			if err := validateEnvName(name); err != nil {
				return err
			}
			// Checked here rather than left to InvokeBlock: an absent block
			// must be rejected before any environment change, and the
			// cancellation check before it must dominate the sources' NUL
			// rejection.
			if inv.block == nil {
				return Usage(errors.New("command has no block"))
			}
			if err := inv.Context().Err(); err != nil {
				return err
			}
			values, err := source()
			if err != nil {
				return err
			}
			return iterate(inv, name, values)
		})})
}

// iterValues returns the sequence the arguments spell: each argument exactly
// one value, in the given order, with no further splitting, expansion, or
// interpretation. A value containing a NUL byte cannot reach a subprocess,
// so the whole sequence is rejected before the first iteration runs.
func iterValues(name string, args []string) (iter.Seq[string], error) {
	for _, value := range args {
		if strings.IndexByte(value, 0) >= 0 {
			return nil, OperationFailed(fmt.Errorf("iteration value for %s contains a NUL byte", name))
		}
	}
	return slices.Values(args), nil
}

// iterLines returns the sequence of lines in the captured stdout, materialized
// by the caller before the first iteration. The delimiter is LF: a trailing
// delimiter does not add a final empty value, and every other byte is
// preserved — no trimming, no empty-line removal, no CR normalization, no
// escape interpretation, no line-length limit.
func iterLines(name, stdout string) (iter.Seq[string], error) {
	if strings.IndexByte(stdout, 0) >= 0 {
		return nil, OperationFailed(fmt.Errorf("captured value for %s contains a NUL byte", name))
	}
	return func(yield func(string) bool) {
		for stdout != "" {
			line, rest, _ := strings.Cut(stdout, "\n")
			if !yield(line) {
				return
			}
			stdout = rest
		}
	}, nil
}

// iterate binds name to each value in turn and executes the invocation's
// block once per value, in the invocation's scope and under its context,
// stopping at the first failing outcome. The binding is temporary: the exact
// previous state — absent, empty, or set — is restored on every exit path,
// including panics, without depending on the execution context.
//
// A restoration failure is engine-classified and joins the outcome without
// replacing a more significant error; on a panic it is logged and the panic
// unwinds with its original value.
func iterate(inv *Invocation, name string, values iter.Seq[string]) (err error) {
	s := inv.State
	prev, hadPrev := s.LookupEnv(name)
	bound := false
	defer func() {
		restoreErr := func() error {
			if !bound {
				return nil
			}
			if hadPrev {
				return s.Setenv(name, prev)
			}
			return s.Unsetenv(name)
		}()
		if restoreErr == nil {
			return
		}
		restoreErr = internal(fmt.Errorf("restore %s: %w", name, restoreErr))
		if r := recover(); r != nil {
			s.Logf("[iter] %v\n", restoreErr)
			panic(r)
		}
		err = joinErr(err, restoreErr)
	}()
	for value := range values {
		if err := inv.Context().Err(); err != nil {
			return err
		}
		bound = true
		if err := s.Setenv(name, value); err != nil {
			return internal(fmt.Errorf("set %s: %w", name, err))
		}
		if res := inv.InvokeBlock(); res.Err != nil {
			return res.Err
		}
	}
	return nil
}

// Match runs the branch whose patterns match a value.
//
//	match VALUE do
//	    case [OPTIONS] PATTERN [PATTERN...] do
//	        ...
//	    end
//
//	    default do
//	        ...
//	    end
//	end
//
// The block's immediate statements are structural declarations — case with
// one or more patterns, or a final default — interpreted by Match itself,
// not registered commands. The first matching case in source order executes,
// through the ordinary invocation machinery, in the current scope and under
// the current context.
func Match() Cmd {
	return Command(
		CmdUsage{
			Summary: "run the branch whose patterns match a value",
			Args:    "VALUE",
			Block:   "<case|default declarations...>",
			Detail: []string{
				"Patterns are literal strings by default. --glob applies Go path.Match semantics to the complete value — the pattern must match all of it, and it does not cross slashes; --regexp applies Go regexp matching, unanchored unless the pattern anchors itself. The modes are mutually exclusive, and multiple patterns in one case are a logical OR.",
				"An unquoted argument that spells an option selects the mode or terminates the options with --; quoted and expanded arguments are always patterns, so expanded data can never become structure. Patterns expand once, when the match statement runs.",
				"The complete structure is validated, and every case's patterns compiled, before any branch executes: every immediate statement must be a case or a default with a nested block, a case needs at least one pattern, at most one default is permitted and only as the final declaration, and conditions, expectations, and background markers on declarations are rejected. A pattern whose glob or regular expression is invalid is a usage failure naming the pattern's location — in unselected branches too. Unselected branch bodies are never inspected beyond their headers.",
				"At most one branch executes: the first matching case, the default when nothing matches, or — without a default — no branch at all, which succeeds and preserves both captured streams. No fallthrough, no implicit scope, context, or operation.",
				"The command cannot run in the background.",
			},
		}, Handlers{Foreground: Inline(func(inv *Invocation) error {
			args := inv.Args
			if len(args) != 1 {
				return ErrUsage
			}
			if inv.block == nil {
				return Usage(errors.New("command has no block"))
			}
			cases, def, err := matchBranches(inv, inv.block)
			if err != nil {
				return err
			}
			if err := inv.Context().Err(); err != nil {
				return err
			}
			for i := range cases {
				if cases[i].matches(args[0]) {
					return inv.Invoke(Call{Block: cases[i].block}).Err
				}
			}
			if def != nil {
				return inv.Invoke(Call{Block: def}).Err
			}
			return nil
		})})
}

// A matchMode is the pattern language of one case declaration.
type matchMode int

const (
	matchExact matchMode = iota
	matchGlob
	matchRegexp
)

func (m matchMode) String() string {
	switch m {
	case matchGlob:
		return "--glob"
	case matchRegexp:
		return "--regexp"
	default:
		return "exact"
	}
}

// A matchCase is one validated case declaration: the expanded patterns with
// their compiled forms, and the branch to execute on a match.
type matchCase struct {
	block    *Block
	patterns []string
	res      []*regexp.Regexp
	mode     matchMode
}

// matches reports whether value matches any of the case's patterns. The
// patterns were validated when the case was compiled, so a malformed glob
// cannot reach path.Match.
func (c *matchCase) matches(value string) bool {
	for i, pattern := range c.patterns {
		var ok bool
		switch c.mode {
		case matchExact:
			ok = pattern == value
		case matchGlob:
			ok, _ = path.Match(pattern, value)
		case matchRegexp:
			ok = c.res[i].MatchString(value)
		}
		if ok {
			return true
		}
	}
	return false
}

// matchBranches validates the immediate structure of a match block and
// compiles every case's patterns — in unselected branches too — before any
// branch executes. It returns the cases in source order and the default
// branch, or nil when there is none. Structural errors are usage failures
// naming the offending declaration's location.
func matchBranches(inv *Invocation, block *Block) ([]matchCase, *Block, error) {
	var (
		cases   []matchCase
		def     *Block
		defSeen bool
	)
	for st := range block.Statements() {
		header := st.HeaderLocation()
		switch st.Name() {
		case "case":
			if defSeen {
				return nil, nil, Usage(Locate(header,
					errors.New("a case declaration cannot follow the default declaration")))
			}
			if len(st.Conditions()) > 0 || st.Expectation() != ExpectSuccess || st.Background() {
				return nil, nil, Usage(Locate(header,
					errors.New("case declarations take no conditions, expectations, or background markers")))
			}
			body := st.Block()
			if body == nil {
				return nil, nil, Usage(Locate(st.Location(),
					errors.New("a case declaration requires a block")))
			}

			var (
				mode       = matchExact
				modeSeen   bool
				terminated bool
				optCount   int
				patternAs  []Arg
			)
			// Options precede patterns: only leading unquoted arguments
			// select the mode or terminate the options. Once a pattern is
			// seen, every remaining argument — however it spells — is a
			// pattern too.
			for _, arg := range st.Args() {
				if !terminated && len(patternAs) == 0 && len(arg) == 1 && !arg[0].Quoted {
					switch arg.Text() {
					case "--glob":
						if modeSeen {
							return nil, nil, Usage(Locate(arg.Location(),
								fmt.Errorf("repeated matching mode %q", arg.Text())))
						}
						modeSeen = true
						mode = matchGlob
						optCount++
						continue
					case "--regexp":
						if modeSeen {
							return nil, nil, Usage(Locate(arg.Location(),
								fmt.Errorf("repeated matching mode %q", arg.Text())))
						}
						modeSeen = true
						mode = matchRegexp
						optCount++
						continue
					case "--":
						terminated = true
						optCount++
						continue
					}
					if strings.HasPrefix(arg.Text(), "--") {
						return nil, nil, Usage(Locate(arg.Location(),
							fmt.Errorf("unknown option %q; the matching modes are %s and %s",
								arg.Text(), matchGlob, matchRegexp)))
					}
				}
				patternAs = append(patternAs, arg)
			}
			if len(patternAs) == 0 {
				return nil, nil, Usage(Locate(header,
					errors.New("a case declaration requires at least one pattern")))
			}
			patterns, err := inv.Expand(patternAs)
			if err != nil {
				return nil, nil, err
			}
			c := matchCase{mode: mode, patterns: patterns, block: body}
			for i, pattern := range patterns {
				// The pattern's index skips the leading options consumed
				// before it.
				patLoc := st.ArgLocation(i + optCount)
				switch mode {
				case matchGlob:
					if _, err := path.Match(pattern, ""); err != nil {
						return nil, nil, Usage(Locate(patLoc,
							fmt.Errorf("invalid glob pattern %q: %v", pattern, err)))
					}
				case matchRegexp:
					re, err := regexp.Compile(pattern)
					if err != nil {
						return nil, nil, Usage(Locate(patLoc,
							fmt.Errorf("invalid regular expression %q: %v", pattern, err)))
					}
					c.res = append(c.res, re)
				}
			}
			cases = append(cases, c)
		case "default":
			if defSeen {
				return nil, nil, Usage(Locate(header,
					errors.New("a second default declaration")))
			}
			if len(st.Conditions()) > 0 || st.Expectation() != ExpectSuccess || st.Background() {
				return nil, nil, Usage(Locate(header,
					errors.New("default declarations take no conditions, expectations, or background markers")))
			}
			if len(st.Args()) > 0 {
				return nil, nil, Usage(Locate(st.Args()[0].Location(),
					errors.New("a default declaration takes no arguments")))
			}
			body := st.Block()
			if body == nil {
				return nil, nil, Usage(Locate(st.Location(),
					errors.New("a default declaration requires a block")))
			}
			defSeen = true
			def = body
		default:
			return nil, nil, Usage(Locate(header,
				fmt.Errorf("unexpected %q declaration in a match block; write case or default", st.Name())))
		}
	}
	return cases, def, nil
}

// Mkdir creates a directory and any needed parent directories.
func Mkdir() Cmd {
	return Command(
		CmdUsage{
			Summary: "create directories, if they do not already exist",
			Args:    "path...",
			Detail: []string{
				"Unlike Unix mkdir, parent directories are always created if needed.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			if len(args) < 1 {
				return nil, ErrUsage
			}
			for _, arg := range args {
				if err := os.MkdirAll(s.Path(arg), 0o777); err != nil {
					return nil, OperationFailed(err)
				}
			}
			return nil, nil
		}})
}

// Mv renames an existing file or directory to a new path.
func Mv() Cmd {
	return Command(
		CmdUsage{
			Summary: "rename a file or directory to a new path",
			Args:    "old new",
			Detail: []string{
				"OS-specific restrictions may apply when old and new are in different directories.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			if len(args) != 2 {
				return nil, ErrUsage
			}
			return nil, OperationFailed(os.Rename(s.Path(args[0]), s.Path(args[1])))
		}})
}

// Program returns a new command that runs the named program, found from the
// host process's PATH (not looked up in the script's PATH).
func Program(name string, cancel func(*exec.Cmd) error, waitDelay time.Duration) Cmd {
	var (
		shortName    string
		summary      string
		lookPathOnce sync.Once
		path         string
		pathErr      error
	)
	if filepath.IsAbs(name) {
		lookPathOnce.Do(func() { path = filepath.Clean(name) })
		shortName = strings.TrimSuffix(filepath.Base(path), ".exe")
		summary = "run the '" + shortName + "' program provided by the script host"
	} else {
		shortName = name
		summary = "run the '" + shortName + "' program from the script host's PATH"
	}

	return Command(
		CmdUsage{
			Summary: summary,
			Args:    "[args...]",
		}, Both(func(inv *Invocation) (Task, error) {
			args := inv.Args
			lookPathOnce.Do(func() {
				path, pathErr = exec.LookPath(name)
			})
			if pathErr != nil {
				return nil, pathErr
			}
			return startCommand(inv, subprocess{
				name:      shortName,
				path:      path,
				args:      args,
				cancel:    cancel,
				waitDelay: waitDelay,
			})
		}))
}

// Replace replaces all occurrences of a string in a file with another string.
func Replace() Cmd {
	return Command(
		CmdUsage{
			Summary: "replace strings in a file",
			Args:    "[old new]... file",
			Detail: []string{
				"The 'old' and 'new' arguments are unquoted as if in quoted Go strings.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			if len(args)%2 != 1 {
				return nil, ErrUsage
			}

			oldNew := make([]string, 0, len(args)-1)
			for _, arg := range args[:len(args)-1] {
				s, err := strconv.Unquote(`"` + arg + `"`)
				if err != nil {
					return nil, Usage(err)
				}
				oldNew = append(oldNew, s)
			}

			r := strings.NewReplacer(oldNew...)
			file := s.Path(args[len(args)-1])

			data, err := os.ReadFile(file)
			if err != nil {
				return nil, OperationFailed(err)
			}
			replaced := r.Replace(string(data))

			return nil, OperationFailed(os.WriteFile(file, []byte(replaced), 0o666))
		}})
}

// Rm removes a file or directory.
//
// If a directory, Rm also recursively removes that directory's
// contents.
func Rm() Cmd {
	return Command(
		CmdUsage{
			Summary: "remove a file or directory",
			Args:    "path...",
			Detail: []string{
				"If the path is a directory, its contents are removed recursively.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			if len(args) < 1 {
				return nil, ErrUsage
			}
			for _, arg := range args {
				if err := removeAll(s.Path(arg)); err != nil {
					return nil, OperationFailed(err)
				}
			}
			return nil, nil
		}})
}

// removeAll removes dir and all files and directories it contains.
//
// Unlike os.RemoveAll, removeAll attempts to make the directories writable if
// needed in order to remove their contents.
func removeAll(dir string) error {
	// module cache has 0444 directories;
	// make them writable in order to remove content.
	filepath.WalkDir(dir, func(path string, info fs.DirEntry, err error) error {
		// chmod not only directories, but also things that we couldn't even stat
		// due to permission errors: they may also be unreadable directories.
		if err != nil || info.IsDir() {
			os.Chmod(path, 0o777)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// Sleep sleeps for the given Go duration or until the script's context is
// cancelled, whichever happens first.
func Sleep() Cmd {
	return Command(
		CmdUsage{
			Summary: "sleep for a specified duration",
			Args:    "duration",
			Detail: []string{
				"The duration must be given as a Go time.Duration string.",
			},
		}, Both(func(inv *Invocation) (Task, error) {
			args := inv.Args
			if len(args) != 1 {
				return nil, ErrUsage
			}

			d, err := time.ParseDuration(args[0])
			if err != nil {
				return nil, Usage(err)
			}

			ctx := inv.Context()
			timer := time.NewTimer(d)
			return func(context.Context) (string, string, error) {
				select {
				case <-ctx.Done():
					timer.Stop()
					return "", "", ctx.Err()
				case <-timer.C:
					return "", "", nil
				}
			}, nil
		}))
}

// Stderr searches for a regular expression in the stderr buffer.
func Stderr() Cmd {
	return Command(
		CmdUsage{
			Summary: "find lines in the stderr buffer that match a pattern",
			Args:    matchUsage + " file",
			Detail: []string{
				"The command succeeds if at least one match (or the exact count, if given) is found.",
				"The -q flag suppresses printing of matches.",
			},
			RegexpArgs: firstNonFlag,
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			return nil, match(s, args, s.Stderr(), "stderr")
		}})
}

// Stdout searches for a regular expression in the stdout buffer.
func Stdout() Cmd {
	return Command(
		CmdUsage{
			Summary: "find lines in the stdout buffer that match a pattern",
			Args:    matchUsage + " file",
			Detail: []string{
				"The command succeeds if at least one match (or the exact count, if given) is found.",
				"The -q flag suppresses printing of matches.",
			},
			RegexpArgs: firstNonFlag,
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			return nil, match(s, args, s.Stdout(), "stdout")
		}})
}

// Stop returns a sentinel error that causes script execution to halt
// and s.Execute to return with a nil error.
func Stop() Cmd {
	return Command(
		CmdUsage{
			Summary: "stop execution of the script",
			Args:    "[msg]",
			Detail: []string{
				"The message is written to the script log, but no error is reported from the script engine.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			args := inv.Args
			if len(args) > 1 {
				return nil, ErrUsage
			}
			// TODO(bcmills): The argument passed to stop seems redundant with comments.
			// Either use it systematically or remove it.
			if len(args) == 1 {
				return nil, stopError{msg: args[0]}
			}
			return nil, stopError{}
		}})
}

// stopError is the sentinel error type returned by the Stop command.
type stopError struct {
	msg string
}

func (s stopError) Error() string {
	if s.msg == "" {
		return "stop"
	}
	return "stop: " + s.msg
}

// Symlink creates a symbolic link.
func Symlink() Cmd {
	return Command(
		CmdUsage{
			Summary: "create a symlink",
			Args:    "path -> target",
			Detail: []string{
				"Creates path as a symlink to target.",
				"The '->' token (like in 'ls -l' output on Unix) is required.",
			},
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			s, args := inv.State, inv.Args
			if len(args) != 3 || args[1] != "->" {
				return nil, ErrUsage
			}

			// Note that the link target args[2] is not interpreted with s.Path:
			// it will be interpreted relative to the directory file is in.
			return nil, OperationFailed(os.Symlink(filepath.FromSlash(args[2]), s.Path(args[0])))
		}})
}

// Wait waits for background operations: with no arguments it joins every
// operation started in the invocation's scope that has not been collected
// yet, in start order, routing each operation's output to the state's
// buffers and log; with names it collects exactly those operations,
// resolved through the scope chain. Each operation's outcome is evaluated
// under its own recorded expectation: a waiting command cannot conceal a
// failed operation behind its own expectation.
//
// An operation canceled by an explicit cancel request is not a failure; any
// other failure the operation reported is. The wait respects the waiting
// invocation's context: operations already complete when the context is
// spent are still collected, and an interruption — cancellation or a
// deadline — names the operation it was interrupted on and leaves it and the
// remaining operations untouched, running and uncollected, for a later wait
// or collection. The interruption is an engine-classified failure.
//
// Operation arguments are references (*name). A bare name still works and
// records a deprecation warning.
func Wait() Cmd {
	return Command(
		CmdUsage{
			Summary: "wait for background operations",
			Args:    "[*name...]",
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			names := make([]string, 0, len(inv.Args))
			for i, arg := range inv.Raw {
				name, ok := arg.Ref()
				if !ok {
					if strings.HasPrefix(arg.Text(), "*") || strings.HasPrefix(inv.Args[i], "*") {
						// A star-shaped token that is not a reference (an
						// invalid name, or an expansion) was meant as one.
						return nil, errNotRef()
					}
					// A bare operation name still works; the reference
					// notation is the recommended spelling.
					name = inv.Args[i]
					inv.Deprecate(fmt.Sprintf("bare operation name %q; write *%s", name, name))
				}
				names = append(names, name)
			}
			if err := inv.waitOperations(names); err != nil {
				return nil, internal(err)
			}
			return nil, nil
		}})
}

// Cancel asks a background operation to stop. The argument is an operation
// reference (*name); a bare name still works and records a deprecation
// warning. Cancellation is a request: the operation terminates by observing
// its context, and the wait command reports how it ended. Canceling an
// operation that has already completed does nothing.
func Cancel() Cmd {
	return Command(
		CmdUsage{
			Summary: "ask a background operation to stop",
			Args:    "*name",
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			if len(inv.Args) != 1 {
				return nil, ErrUsage
			}
			name, ok := inv.Raw[0].Ref()
			if !ok {
				if strings.HasPrefix(inv.Raw[0].Text(), "*") || strings.HasPrefix(inv.Args[0], "*") {
					return nil, errNotRef()
				}
				name = inv.Args[0]
				inv.Deprecate(fmt.Sprintf("bare operation name %q; write *%s", name, name))
			}
			op := inv.lookupOperation(name)
			if op == nil {
				return nil, internal(fmt.Errorf("unknown operation %q", name))
			}
			op.Cancel()
			return nil, nil
		}})
}

// With runs a block in a scope prepared by an initializer command.
//
//	with <initializer> [arg...] do
//	    <action...>
//	end
//
// With opens a child scope, invokes the initializer command in it, and —
// when the initializer succeeded — executes the block in the same scope. The
// scope is disposed afterwards, on every path: commands and values the
// initializer bound through [Invocation.Scope] disappear, its cleanups run,
// and background operations the block started are canceled and reported. A
// failing initializer prevents the block and fails the statement; cleanup
// failures are terminal. With does not run in the background.
func With() Cmd {
	return Command(
		CmdUsage{
			Summary: "prepare a scope, then run the block in it",
			Args:    "<initializer> [arg...]",
			Block:   "<action...>",
		}, Handlers{Foreground: func(inv *Invocation) (Task, error) {
			if len(inv.Args) == 0 {
				return nil, ErrUsage
			}
			return nil, inv.InvokeScopedBlock(func(s *Scope) error {
				return inv.Invoke(Call{
					Scope: s,
					Name:  inv.Args[0],
					Args:  inv.Raw[1:],
				}).Err
			}).Err
		}})
}
