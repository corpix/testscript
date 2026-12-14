# testscript

A small, customizable scripting language for writing tests: each script is a
sequence of commands executed against a sandboxed working directory, with
conditions, expectations, background operations, and user-defined block
commands.

```go
import (
	"context"
	"os"
	"strings"
	"testing"

	"git.tatikoma.dev/corpix/testscript"
)
```

The engine ships a set of Unix-flavored commands (`exec`, `grep`, `cmp`,
`capture`, `iter`, `match`, `mkdir`, `exists`, `wait`, `cancel`, …) and conditions
(`GOOS`, `exec:foo`, `root`, …). See [doc.go](doc.go) for the complete language reference and the
extension contracts.

## Example

One test that registers two custom commands — a scoped resource and a message
logger — and runs a script using them:

```go
func TestService(t *testing.T) {
	e := testscript.NewEngine()
	register := func(name string, cmd testscript.Cmd) {
		if err := e.Register(name, cmd); err != nil {
			t.Fatal(err)
		}
	}

	// with <name> do … end: open a resource, run the block in a scope
	// that releases the resource afterwards.
	register("with", testscript.Command(
		testscript.CmdUsage{Summary: "acquire a resource", Args: "name", Block: "<action...>"},
		testscript.Handlers{Foreground: func(inv *testscript.Invocation) (testscript.Task, error) {
			return nil, inv.InScope(func(s *testscript.Scope) error {
				if err := s.SetValue("res", inv.Args[0]); err != nil {
					return err
				}
				if err := s.OnCleanup(func(context.Context) error {
					return inv.Invoke(testscript.Call{
						Scope: s,
						Name:  "note",
						Args:  []testscript.Arg{testscript.Literal("released " + inv.Args[0])},
					}).Err
				}); err != nil {
					return err
				}
				return inv.Invoke(testscript.Call{Scope: s, Block: inv.Block()}).Err
			})
		}}))
	register("note", testscript.Command(
		testscript.CmdUsage{Summary: "record a message", Args: "what..."},
		testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
			t.Log(strings.Join(inv.Args, " "))
			return nil
		})})

	s, err := testscript.NewState(context.Background(), t.TempDir(), os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	scripttest.Run(t, e, s, "scenario.txt", strings.NewReader(`
[exec:sh] exec sh -c './setup.sh'
mkdir data
exec serve --addr :8080 &server
! exists panics.log
with db do
    note migrated
end
cancel *server
wait *server
`))
}
```

The same script, annotated — one feature per line:

```text
[exec:sh] exec sh -c './setup.sh'   # guarded: runs only when sh is on PATH
mkdir data                          # built-in command
exec serve --addr :8080 &server     # background operation, named "server"
! exists panics.log                 # expectation: must not exist
with db do                          # user-defined block command
    note migrated                   #   the handler executes this body
end
cancel *server                      # cooperative cancellation
wait *server                        # collect the outcome
```

Conditions guard statements and block headers; `!`/`?` set expectations that
only classified failures satisfy; `&name` reserves a background operation that
`cancel` and `wait` collect; `do`/`end` blocks are executed by user-defined
handlers through the same dispatcher as every other statement.

## Custom matching modes

`match` is extensible at construction: `MatchWithMatchers` builds a match
command that recognizes additional modes as `case --NAME` options alongside
the built-in `--glob`, `--regexp`, and `--exact` modes. A `Matcher` compiles
one written pattern into a `Predicate`, which the command evaluates against
the matched value — `true` for a match, `false` for a non-match, and an
error for a failure of the evaluation itself, which terminates the command:
an ordinary failure as an operation failure located at the pattern, the
context's cancellation or deadline in its engine form. Matchers see no
interpreter state, so matching stays independent of script execution:

```go
cmds["match"], err = testscript.MatchWithMatchers(
    map[string]testscript.Matcher{
        "range": func(pattern string) (testscript.Predicate, error) {
            lo, hi, found := strings.Cut(pattern, ":")
            if !found {
                return nil, fmt.Errorf("range %q: write lo:hi", pattern)
            }
            lower, err := strconv.Atoi(lo)
            if err != nil {
                return nil, fmt.Errorf("range %q: invalid lower bound: %v", pattern, err)
            }
            upper, err := strconv.Atoi(hi)
            if err != nil {
                return nil, fmt.Errorf("range %q: invalid upper bound: %v", pattern, err)
            }
            return func(ctx context.Context, value string) (bool, error) {
                n, err := strconv.Atoi(value)
                if err != nil {
                    return false, nil // not a number: a non-match, not a failure
                }
                return n >= lower && n <= upper, nil
            }, nil
        },
    })
```

```text
match 1400 do
    case --range 1280:1500 do
        echo valid-mtu
    end
    default do
        echo invalid-mtu
    end
end
```

The registry is validated and copied at construction — names are lowercase
identifiers starting with a letter, nil matchers and built-in names are
rejected — and every pattern compiles before any branch executes,
unselected branches included.

## Status

Stable for downstream test-harness development. The execution model,
lifetimes, and extension contracts are documented in [doc.go](doc.go); tests
in this repository demonstrate every documented behavior.
