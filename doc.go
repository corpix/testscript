// Package testscript implements a small, customizable, platform-agnostic scripting
// language.
//
// Scripts are run by an [Engine] configured with a set of available commands
// and conditions that guard those commands. Each script has an associated
// working directory and environment, along with a buffer containing the stdout
// and stderr output of a prior command, tracked in a [State] that commands can
// inspect and modify.
//
// The default commands configured by [NewEngine] resemble a simplified Unix
// shell.
//
// # Script Language
//
// Each line of a script is parsed into a sequence of space-separated command
// words, with environment variable expansion within each word and # marking an
// end-of-line comment. Additional variables named ':' and '/' are expanded
// within script arguments (expanding to the value of os.PathListSeparator and
// os.PathSeparator respectively) but are not inherited in subprocess
// environments.
//
// Adding single quotes around text keeps spaces in that text from being treated
// as word separators and also disables environment variable expansion.
// Inside a single-quoted block of text, a repeated single quote indicates
// a literal single quote, as in:
//
//	'Don''t communicate by sharing memory.'
//
// A line beginning with # is a comment and conventionally explains what is
// being done or tested at the start of a new section of the script.
// Inside a block body, a # line is a comment only.
//
// A command whose final unquoted argument is `do` is a block header: the
// following statements through the matching `end` are its block. A block
// command is defined outside the engine — a handler that finds its block
// through [Invocation.Block] and executes it as described below — and the
// parser never consults the command registry to find block structure.
// Quoting protects the delimiters ('do' and 'end' stay ordinary arguments),
// and blank lines are ignored.
//
//	with resource do
//	    inspect resource
//	end
//
// Statements before `do` apply to the whole block: conditions guard it, and
// expectations apply to the outcome of the block's command.
//
//	[GOOS:linux] with resource do
//	    inspect resource
//	end
//
// Commands are executed one at a time, and errors are checked for each command;
// if any command fails unexpectedly, no subsequent commands in the script are
// executed.
//
// The command prefix ! indicates that the command on the rest of the line
// must fail instead of succeeding. Only failures that a command classified
// explicitly — with [OperationFailed] or [Assertion] — satisfy a negative assertion:
// usage errors, unclassified errors, engine errors, and cancellation are
// reported even under !, because they say nothing about what the command would
// have done.
// The command prefix ? indicates that the command may fail: like !, it
// tolerates only explicitly classified operation and assertion failures.
//
//	grep 'no match' output.txt
//	! exists missing.txt
//	? flaky-command
//
// The command prefix [cond] indicates that the command on the rest of the line
// should only run when the condition is satisfied.
//
//	[GOOS:linux] go build ./...
//
// A condition can be negated: [!root] means to run the rest of the line only if
// the user is not root. Multiple conditions may be given for a single command;
// the command runs only when all of them are satisfied.
//
//	[!root] create user-files
//	[linux] [amd64] skip
//
// The built-in capture command — capture [--stderr] [--raw] NAME — stores
// the captured output — stdout by default, the captured stderr with --stderr
// — in an environment variable, so a later statement can reuse an
// intermediate result as an ordinary argument.
// Without --raw it removes exactly one trailing newline; --raw keeps the
// captured text unchanged. Capture observes the output without consuming or
// replacing it: both captured streams are preserved, the same output can be
// captured repeatedly, and the command does not run in the background. The
// value is an ordinary environment variable — statements expand it,
// subprocesses inherit it, and it obeys the usual lifetime rules — and
// capturing a value that contains a NUL byte is an operation failure that
// leaves the variable unchanged:
//
//	exec cat response.txt
//	capture VALUE
//	echo got $VALUE
//	stdout '^got hello$'
//
// The built-in iter command runs a block once per value of an iteration
// source. iter values NAME [VALUE...] do ... end iterates its arguments —
// each argument exactly one value, expanded once before the iteration
// begins — and iter lines NAME do ... end iterates the lines of the
// captured stdout, read once before the first iteration: LF delimits, a
// trailing delimiter adds no final empty value, and every other byte is
// preserved. A value containing a NUL byte is an operation failure before
// any iteration runs. NAME is an ordinary environment variable, temporarily
// bound for the duration of the invocation: statements expand it,
// subprocesses inherit it, and when the iterator exits — on success,
// failure, cancellation, or panic — its exact previous state is restored,
// with an originally absent variable becoming absent again. Each block
// execution runs in the existing scope; a failing block stops the iteration
// and reports its outcome, and an empty sequence is a successful invocation
// whose block never executes. Iterators nest, including on the same name.
//
//	iter values NS core edge do
//	    exec inspect --namespace $NS
//	    stdout 'ready'
//	end
//
//	exec cat interfaces.txt
//	iter lines IFACE do
//	    inspect $IFACE
//	end
//
// The built-in match command runs one branch of a block, selected by a
// value:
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
// case and default are structural declarations interpreted by match — they
// are not registered commands. Patterns are literal strings by default;
// --glob applies Go path.Match semantics to the complete value, and
// --regexp applies Go regexp matching, unanchored unless the pattern
// anchors itself; --exact selects the literal default explicitly. Multiple
// patterns in one case are a logical OR, and the modes are mutually
// exclusive. An unquoted argument that spells an option selects the mode
// or terminates the options with --; quoted and expanded arguments are
// always patterns. The complete structure is validated, and every pattern
// compiled, before any branch executes — a pattern its mode cannot compile
// is a usage failure naming the pattern's location, in unselected branches
// too. At most one branch executes: the first matching case in source
// order, the default when nothing matches, or none — which succeeds and
// preserves both captured streams.
//
// A match command built with [MatchWithMatchers] recognizes additional
// matching modes: a [Matcher] supplied under a name is selected with the
// option that name spells. A matcher compiles one written pattern into a
// [Predicate], which evaluates it against the matched value — true for a
// match, false for a non-match, and an error for a failure of the
// evaluation itself, which terminates the command — an ordinary failure as
// an operation failure located at the pattern, the context's cancellation
// or deadline in its engine form — and never falls back to a later pattern
// or the default branch. Matchers and predicates see no interpreter state,
// so matching stays independent of script execution.
//
// Package testscript is particularly good for writing tests; its own execution
// core is covered by characterization and composition tests.
//
// # Execution Model
//
// Every command execution — a script statement or a nested programmatic
// invocation — takes the same path through the dispatcher: condition
// evaluation, command resolution, argument expansion (after the resolved
// command's [CmdUsage.RegexpArgs] ran on the raw text), a synchronous handler
// call in the calling goroutine, output routing, and outcome evaluation.
//
// Parsed statements are immutable and can be executed repeatedly against
// different environments. Handlers that invoke other commands forward
// [Invocation.Raw] fragments so the invoked command's own expansion rules
// apply, and use [Literal] for computed arguments; nothing is expanded twice.
//
// A command declares its execution modes structurally, through
// [Handlers]: [Handlers.Foreground] serves foreground statements, and
// [Handlers.Background] serves background statements and the targets of
// Start and Forward. An unsupported mode is a usage error rejected before
// the handler runs. The handler outcomes are uniform:
//
//	handler result      foreground                        background
//	nil, nil            success                           success only if the reservation is satisfied
//	task, nil           task runs synchronously           task initiates the reserved operation
//	nil, error          classified outcome propagated     same
//	task, error         internal error in both modes      same
//
// Context cancellation is the authoritative lifetime termination signal for
// resources associated with that context: cancellation initiates the
// cleanup, and a task returns only after the cleanup it is responsible for
// has completed. During a background handler, [Invocation.Context] is the
// operation context — the same value the task receives — and the engine
// cancels it on every terminal path: completion, explicit cancellation,
// scope disposal, lineage discard, deadline, failed initiation, failed
// forward, and a task rejected after the handler ran. A foreground
// invocation context does not necessarily terminate when the handler
// returns: handler-local resources follow ordinary Go scoping, scope-owned
// resources use [Scope.OnCleanup], and operation-owned resources use
// [Invocation.OnCleanup] — registered cleanups the engine runs
// synchronously at the operation's end, after cancellation and before the
// operation is observed as complete.
//
// [Invocation.Invoke] adds a dispatcher frame only: no state isolation, no
// resource ownership, no cleanup boundaries. Nesting depth is bounded. An
// outstanding background reservation does not restrict Invoke: independent
// synchronous execution never touches the calling statement's intent.
// [Invocation.Start] initiates an independent background operation — named or
// anonymous — owned by the selected scope, under the same capability
// validation and satisfaction rules as a script statement with a trailing &.
// [Invocation.Forward] delegates the calling statement's execution, in the
// foreground and the background alike: in the foreground it runs the target
// synchronously, in a background statement it transfers the statement's
// reservation. A forward cannot rename an operation, because the reserved
// name travels with the reservation.
//
// A command classifies its failures with [OperationFailed], [Assertion] or [Usage].
// Unclassified errors, usage errors, engine errors and cancellation are
// terminal: only classified operation and assertion failures satisfy a
// negative assertion or are tolerated by "?". Control outcomes such as stop
// propagate untouched. The engine holds no retry policy and no
// domain-specific behavior.
//
// An invocation runs under the context [Invocation.Context] reports: the
// state's base context, or a context derived from it for this invocation
// through [Call.Derive]. A derivation must return a context and a cancel
// function derived from the caller's context — parent cancellation and
// deadlines reach the nested execution through that derivation. The engine
// owns the returned cancel function and calls it exactly once when the
// invocation completes; Derive itself must never call it. A derivation that
// ignores the caller's context detaches the nested execution from parent
// cancellation and deadlines: that is the derivation author's contract to
// keep. Commands that honor cancellation and deadlines read the invocation
// context.
//
// A [Scope] is an explicit region of nested execution: [Invocation.InScope]
// runs a function with a child scope whose command bindings and values
// shadow the outer scopes ahead of the engine registry. Disposal is
// deterministic and exactly once, on every path including panics, and
// cleanups registered with [Scope.OnCleanup] run in reverse order with a
// context that the execution context cannot cancel. Cleanup failures are
// engine-classified: they join next to the primary outcome and no expectation
// can absorb them.
//
// A nested execution is governed by a selected scope through [Call.Scope]:
// resolution walks that scope and its parents, and background work started
// under the call is owned by it. A selected scope must be live and belong to
// the invoking invocation's execution state. Context and capture are
// invocation concerns — they are inherited from the caller regardless of the
// selection — while ownership and visibility are scope concerns and follow
// the selected scope. A forwarding statement's reservation keeps its original
// owner: delegation never moves it to the dispatched scope. Forwarding into a
// scope whose lifetime is shorter than the delegated work is the author's
// decision to make: the engine tracks no ownership across that boundary, and
// a scope disposal does not wait on operations it does not own.
//
// [Invocation.InvokeBlock] executes a command's own block once;
// [Invocation.InvokeScopedBlock] runs setup in a fresh child scope and then
// the block inside it, disposing the scope on every path. Both are
// compositions of the general primitives.
//
// A background command — a script statement with a trailing "&" marker,
// optionally naming the operation ("&name") — reserves an [Operation] owned
// by the invocation's scope: the root scope at the top level, the innermost
// open scope inside one. The reservation is immediate — the name is claimed
// before the command runs, so a later claim of it collides before side
// effects — and the operation is started when the command produces its task.
//
//	fetch &data
//	sleep 1s &
//
// Any command with a Background handler hands its statement to another
// command with [Invocation.Forward]: in the foreground the target runs
// synchronously, and in a background statement the reserved operation is
// continued — under the reserved name and expectation, however deep the
// modifiers nest. A reservation is satisfied at most once; a failed forward
// restores it, and the handler may retry the forward or fall back to its own
// task. An
// operation outlives its initiating invocation and
// is canceled when its owner scope is disposed, or when the state's base
// context is canceled: every scope derives a cancellation lineage from its
// parent — the root's from the state's context — and registered operations
// watch it, so owner cancellation reaches them with its cause while the
// opening invocation's disposal does not touch them. [Wait] collects
// operations by name or in aggregate — respecting the waiting invocation's
// context — and [Cancel] asks one to stop:
//
//	cancel *data
//	wait *data
//	wait
//
// Cancellation is a request, not
// completion: an explicitly canceled operation is not a failure, while an
// operation canceled by its scope's disposal is reported
// when the state is torn down. Scope disposal joins owned operations before
// running the scope's cleanups, so resources a dependent operation uses stay
// available until the operation has terminated. A panicking task is a
// programming defect, not an operation failure: the engine recovers it — one
// panic cannot take down the process or leave waiters blocked — completes
// the operation, and reports an engine-classified failure carrying the panic
// value and stack, which no expectation absorbs.
//
// A delegated forward registers exactly one operation: the one its nested
// command starts.
//
// An operation reference — an unquoted argument of the form *name — names a
// started operation: commands resolve it through the invocation's scope
// chain with [Invocation.ResolveRef], and the built-in wait and cancel
// commands take references. A reference is a literal identifier: quoting
// escapes it, and a non-reference argument resolved as one is a usage
// error, while an unknown reference is an engine-classified error no
// expectation can cover.
//
// A background command can publish a value on its operation with
// [Invocation.Publish]: publication is synchronous with initiation, so the
// next statement resolves the published value — [Operation.Resource] —
// before the background task runs. The value is available until the
// operation completes or its reservation is released or discarded; the
// producing command owns the value's cleanup, and the engine never closes
// published values. The cooperative lifecycle is an open operation canceled
// and waited on by name:
//
//	resource open example &session
//	resource inspect *session
//	cancel *session
//	wait *session
//
// A block command takes a parsed body: a script statement whose final
// unquoted argument is `do` opens one, closed by a matching `end`. The
// handler finds the body through [Invocation.Block] and executes it — zero,
// one, or many times, under whatever context it derives and inside whatever
// scope it opens — with [Invocation.InvokeBlock], with [Call.Block] through
// an [Invocation.Invoke] or [Invocation.Forward] call, or through
// [Invocation.InvokeScopedBlock] when the block's resources live in a scope.
// Block execution goes through the same dispatcher as every
// statement: scope-aware resolution, deferred expansion, output capture,
// classified outcomes, and control flow behave identically inside a block,
// and statements keep their source locations across repeated execution and
// delegation. The body's outcome reaches the script through the command's
// Run: report it there. An outcome carried only by a background task that
// is never waited on surfaces at the state's teardown instead of ending the
// script. A command's usage declares whether it takes a block; a block
// supplied to a command that declares none is rejected before the command
// runs.
//
// # Structural Composition
//
// A block command may interpret its block instead of executing it as an
// opaque program: the parsed statements are inspectable through an
// immutable public view. [Block.Statements] and [Block.At] yield
// [Statement] values — the command name, the unexpanded arguments, the
// nested block, conditions, expectation, background intent, and exact
// source locations — and [Block.Slice] selects a contiguous fragment of
// the block for execution. Nothing in the view mutates the parsed
// program: argument and condition views are copies, and a slice shares
// the immutable statements with the original block.
//
// Positions are bytes: lines and columns are one-based, offsets are
// zero-based from the start of the script, and ends are exclusive, so
// src[loc.Start.Offset:loc.End.Offset] is the span itself. Statements
// built programmatically carry no location; [SourceLocation.Valid]
// distinguishes them.
//
// Parsed arguments expand through [Invocation.Expand], against the
// invocation's current environment, without executing anything or
// touching interpreter state — a structural command decides when
// expansion happens, and the same parsed block can be interpreted
// repeatedly against different live values. Errors produced outside a
// command frame take a source location through [Locate], keeping their
// classification intact.
//
// The built-in match is the reference consumer, and a third-party
// structural command needs nothing more:
//
//	plan := testscript.Command(
//	    testscript.CmdUsage{Summary: "run step declarations", Block: "<step declarations...>"},
//	    testscript.Handlers{Foreground: testscript.Inline(func(inv *testscript.Invocation) error {
//	        for st := range inv.Block().Statements() {
//	            if st.Name() != "step" {
//	                return testscript.Usage(testscript.Locate(st.HeaderLocation(),
//	                    fmt.Errorf("unexpected %q declaration; write step", st.Name())))
//	            }
//	            names, err := inv.Expand(st.Args())
//	            if err != nil {
//	                return err
//	            }
//	            log.Println("run step " + names[0])
//	            if err := inv.Invoke(testscript.Call{Block: st.Block()}).Err; err != nil {
//	                return err
//	            }
//	        }
//	        return nil
//	    })}),
//
// # Lifetimes and Teardown
//
// A [State] is one script execution environment: working directory,
// environment, output buffers, and the root scope that owns top-level
// resources and operations. [Engine.Execute] runs one script on it; while
// it runs, the state is single-goroutine — handlers, tasks they start, and
// waiters must coordinate around it. After Execute returns, the host tears
// the execution down with [State.CloseAndWait]: scopes and operations are
// disposed, joined, and reported, and the state's base context is canceled.
// CloseAndWait is a host transition: it must not be called while an
// execution is active (it is rejected), or from a handler, task, or
// cleanup. Disposal failure — an operation that ignores cancellation — is
// reported, the context is canceled regardless, and the teardown stays
// retryable: a later CloseAndWait completes once the operations terminate.
//
// An [Invocation] exists for one command execution: it carries the expanded
// arguments, the execution context, and the view of the scope chain. It
// ends when the command's Run returns; operations it reserved outlive it.
// A [Scope] lives from [Invocation.InScope] until its function returns; its
// cleanups and the operations it owns are disposed then. An [Operation]
// lives from its reservation — when its background statement starts — until
// its task completes and its result is collected or the state is torn
// down.
//
// # Extension Author Obligations
//
// Handlers run synchronously on the goroutine executing the script: a
// handler that pins that goroutine (for namespace-style execution) covers
// the whole synchronous body, including nested invocations. Background
// tasks run in their own goroutines and must capture what they need during
// Run and leave interpreter state access to the script goroutine. All tasks
// honor the invocation context and report their outcome by returning.
// Classify every failure with [OperationFailed],
// [Assertion] or [Usage]; report a block's outcome through Run rather than
// a background task; forward [Invocation.Raw] fragments to preserve
// quoting; and never call the cancel function returned by [Call.Derive].
// Concurrent [Engine.Execute] calls on one engine with separate states are
// supported — the registry is frozen at the first execution.
//
// # Composition Example
//
// Block commands compose the primitives above into test-harness semantics
// without engine support. A scoped resource:
//
//	with db do
//	    migrate
//	end
//
// is a handler that acquires the resource and registers its cleanup in
// [Invocation.InvokeScopedBlock]'s setup, with the block executed inside the
// scope — the exact composition the built-in with command implements: with
// resource open db do ... end opens a scope, runs the initializer in it, and
// executes the block there. A deadline modifier:
//
//	timeout 10s do
//	    slow-command
//	end
//
// is a handler that invokes the block with [Call.Derive]. A transparent
// modifier — one that hands its whole statement onward, foreground or
// background — is one [Invocation.Forward] call. Retrying
// supervision inspects the classified result and decides the policy:
//
//	eventually 5s do
//	    flaky-command
//	end
//
// its handler retries [OperationFailed] and [Assertion] outcomes with
// [Invocation.InvokeBlock], and propagates everything else — the engine holds
// no retry policy. See the composition tests for complete handlers built only
// from the public API.
package testscript
