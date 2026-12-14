// Compatibility tests: the Tree-sitter grammar and the Go parser must
// agree on the interpretation of supported syntax.
//
// TestTreeSitterCompat dumps a normalized interpretation of each fixture
// from the Go parser (parseStmt is the source of truth) and from the
// tree-sitter CLI's S-expression tree, and compares the two sequences.
// The CLI is part of the development environment and its absence fails
// the tests rather than skipping them.
//
// TestTreeSitterCompatDivergences pins the sanctioned differences on
// malformed input: places where the Go parser reports an error that
// tree-sitter represents structurally (an ERROR region, a condition
// node, a doubled prefix) rather than by failing the parse.

package testscript

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/txtar"
)

// dumpGoFixture walks the fixture's script with the Go parser and returns
// the normalized interpretation: SEC for column-zero section comments, S
// for statements (nested block bodies indented), ERR for parse errors,
// FILE/C for archive sections and their opaque content lines.
func dumpGoFixture(ar *txtar.Archive) []string {
	var out []string
	script := string(ar.Comment)
	if script != "" {
		out = append(out, "SCRIPT")
		lines := strings.Split(strings.TrimSuffix(script, "\n"), "\n")
		i := 0
		walkGoLines(lines, 0, &i, &out)
	}
	for _, f := range ar.Files {
		out = append(out, "FILE "+f.Name)
		data := string(f.Data)
		if data == "" {
			continue
		}
		for _, l := range strings.Split(strings.TrimSuffix(data, "\n"), "\n") {
			out = append(out, "C "+l)
		}
	}
	return out
}

// walkGoLines consumes lines from *i through the end of the current
// block body (a bare `end` at depth > 0 returns with *i positioned after
// the `end` line), appending normalized dump lines.
func walkGoLines(lines []string, depth int, i *int, out *[]string) {
	for *i < len(lines) {
		line := lines[*i]
		*i++
		if depth == 0 && strings.HasPrefix(line, "#") {
			*out = append(*out, "SEC "+line)
			continue
		}
		st, err := parseStmt("fixture", *i, 0, line)
		if err == errEndBlock {
			if depth == 0 {
				*out = append(*out, fmt.Sprintf("ERR %d: %v", *i, err))
			}
			return
		}
		if err != nil {
			*out = append(*out, fmt.Sprintf("ERR %d: %v", *i, err))
			continue
		}
		if st == nil {
			continue
		}
		var tail []string
		if st.opensBlock {
			tail = append(tail, "do")
		}
		if st.background {
			if st.opName != "" {
				tail = append(tail, "bg="+st.opName)
			} else {
				tail = append(tail, "bg")
			}
		}
		*out = append(*out, fmt.Sprintf(
			"%sS want=%q conds=%q cmd=%q args=%q tail=%q",
			strings.Repeat("  ", depth),
			st.want.prefix(), condField(st.conds), st.name,
			fmt.Sprintf("%q", argTexts(st.args)), strings.Join(tail, "+")))
		if st.opensBlock {
			walkGoLines(lines, depth+1, i, out)
		}
	}
}

func condField(conds []CondGuard) string {
	var parts []string
	for _, c := range conds {
		s := c.Tag
		if c.Negated {
			s = "!" + s
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

// tsTree is the parsed tree-sitter CLI output together with the source it
// covers, so node text can be recovered from the ranges the CLI prints.
type tsTree struct {
	source    string
	lineStart []int
	root      *tsNode
}

func (t *tsTree) text(n *tsNode) string {
	if n.start < 0 || n.end <= n.start || n.end > len(t.source) {
		return ""
	}
	return t.source[n.start:n.end]
}

// tsNode is one node of the S-expression output.
type tsNode struct {
	kind     string
	field    string
	start    int // byte offset into the source
	end      int
	startRow int
	children []*tsNode
	payload  string // the text of a MISSING or UNEXPECTED node
}

var (
	tsFooterRe = regexp.MustCompile(`\tParse:`)
	tsRangeRe  = regexp.MustCompile(`^\[(\d+), (\d+)\] - \[(\d+), (\d+)\]$`)
)

func parseTSExpr(t *testing.T, out string, source string) *tsTree {
	t.Helper()
	lineStart := []int{0}
	for i, r := range source {
		if r == '\n' {
			lineStart = append(lineStart, i+1)
		}
	}
	offset := func(row, col int) int {
		if row >= len(lineStart) {
			return len(source)
		}
		off := lineStart[row] + col
		if off > len(source) {
			return len(source)
		}
		return off
	}

	type tok struct {
		kind string // "(", ")", "word", "str", "range"
		text string
		r    [4]int
	}
	var toks []tok
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if tsFooterRe.MatchString(line) {
			continue
		}
		rs := []rune(line)
		for i := 0; i < len(rs); {
			switch {
			case rs[i] == '(':
				toks = append(toks, tok{kind: "(", text: "("})
				i++
			case rs[i] == ')':
				toks = append(toks, tok{kind: ")", text: ")"})
				i++
			case rs[i] == ' ' || rs[i] == '\t':
				i++
			case rs[i] == '"':
				j := i + 1
				for j < len(rs) && rs[j] != '"' {
					j++
				}
				toks = append(toks, tok{kind: "str", text: string(rs[i+1 : j])})
				i = j + 1
			case rs[i] == '[':
				j := i
				for j < len(rs) && rs[j] != ']' {
					j++
				}
				// The CLI prints ranges as '[r, c] - [r, c]'; consume both
				// halves so the full-shape regex matches.
				end := j + 1
				k := end
				for k < len(rs) && rs[k] == ' ' {
					k++
				}
				if k < len(rs) && rs[k] == '-' {
					k++
					for k < len(rs) && rs[k] == ' ' {
						k++
					}
					if k < len(rs) && rs[k] == '[' {
						m := k
						for m < len(rs) && rs[m] != ']' {
							m++
						}
						end = m + 1
					}
				}
				m := tsRangeRe.FindStringSubmatch(string(rs[i:end]))
				if m == nil {
					i = end
					continue
				}
				var r [4]int
				for k := 1; k <= 4; k++ {
					r[k-1], _ = strconv.Atoi(m[k])
				}
				toks = append(toks, tok{kind: "range", text: string(rs[i:end]), r: r})
				i = end
			default:
				j := i
				for j < len(rs) && rs[j] != '(' && rs[j] != ')' && rs[j] != ' ' && rs[j] != '[' {
					j++
				}
				w := string(rs[i:j])
				i = j
				if w == "-" {
					continue
				}
				kind := "word"
				if strings.HasSuffix(w, ":") {
					kind = "field"
					w = strings.TrimSuffix(w, ":")
				}
				toks = append(toks, tok{kind: kind, text: w})
			}
		}
	}
	pos := 0
	var read func() *tsNode
	read = func() *tsNode {
		if pos >= len(toks) || toks[pos].kind != "(" {
			return nil
		}
		pos++ // consume (
		n := &tsNode{start: -1, end: -1}
		if pos < len(toks) && toks[pos].kind == "word" {
			n.kind = toks[pos].text
			pos++
		}
		if pos < len(toks) && toks[pos].kind == "range" {
			r := toks[pos].r
			n.start = offset(r[0], r[1])
			n.end = offset(r[2], r[3])
			n.startRow = r[0]
			pos++
		}
		for pos < len(toks) && toks[pos].kind != ")" {
			switch toks[pos].kind {
			case "str":
				n.payload = toks[pos].text
				pos++
			case "field":
				field := toks[pos].text
				pos++
				child := read()
				if child == nil {
					return nil
				}
				child.field = field
				n.children = append(n.children, child)
			case "(":
				child := read()
				if child == nil {
					return nil
				}
				n.children = append(n.children, child)
			default:
				pos++
			}
		}
		if pos < len(toks) {
			pos++ // consume )
		}
		return n
	}
	root := read()
	if root == nil {
		t.Fatalf("failed to parse tree-sitter S-expression output:\n%s", out)
	}
	return &tsTree{source: source, lineStart: lineStart, root: root}
}

// tsFixtureDump projects the tree-sitter tree into the same normalized
// lines as dumpGoFixture.
func tsFixtureDump(t *testing.T, tree *tsTree, comment string) []string {
	t.Helper()
	var out []string
	if comment != "" {
		out = append(out, "SCRIPT")
	}
	var walk func(n *tsNode, depth int)
	walk = func(n *tsNode, depth int) {
		switch n.kind {
		case "source_file", "file_section", "file_content":
			for _, c := range n.children {
				walk(c, depth)
			}
		case "file_marker":
			text := tree.text(n)
			text = strings.TrimSuffix(strings.TrimSuffix(text, "\n"), "\r")
			var name string
			if len(text) >= 7 {
				name = strings.TrimSpace(text[3 : len(text)-3])
			}
			out = append(out, "FILE "+name)
		case "content_line":
			text := strings.TrimSuffix(strings.TrimSuffix(tree.text(n), "\n"), "\r")
			out = append(out, "C "+text)
		case "section_comment":
			if depth == 0 {
				text := strings.TrimSuffix(strings.TrimSuffix(tree.text(n), "\n"), "\r")
				out = append(out, "SEC "+text)
			}
		case "comment", "block_end", "block_opener", "block_background", "marker_block":
			// invisible syntax, or merged into the block header line
		case "ERROR", "MISSING", "UNEXPECTED":
			out = append(out, fmt.Sprintf("ERR %d: %s", n.startRow+1, n.kind))
		case "statement":
			out = append(out, tsStatementLine(tree, n, depth, nil))
		case "block_statement":
			var header *tsNode
			for _, c := range n.children {
				if c.kind == "statement" && header == nil {
					header = c
				}
			}
			var tail []string
			for _, c := range n.children {
				switch c.kind {
				case "block_background", "marker_block":
					tail = append(tail, markerTail(tree.text(c))...)
				}
			}
			if tail == nil {
				tail = []string{"do"}
			}
			if header != nil {
				out = append(out, tsStatementLine(tree, header, depth, tail))
			}
			for _, c := range n.children {
				switch c.kind {
				case "statement":
					if c == header {
						continue
					}
				case "block_end", "block_opener", "block_background", "marker_block":
					continue
				}
				walk(c, depth+1)
			}
		default:
			out = append(out, fmt.Sprintf("?? %s", n.kind))
		}
	}
	walk(tree.root, 0)
	return out
}

func tsStatementLine(tree *tsTree, n *tsNode, depth int, tail []string) string {
	var want, conds []string
	var cmd string
	var args []string
	var bg string
	var collect func(c *tsNode)
	collect = func(c *tsNode) {
		switch c.kind {
		case "outcome_prefix":
			want = append(want, tree.text(c))
		case "condition":
			conds = append(conds, strings.Trim(tree.text(c), "[]"))
		case "unquoted_fragment", "quoted_fragment":
			// The command (field "command") or a bare leading-argument
			// fragment (no field).
			if c.field == "command" {
				cmd = tsArgText(tree, c)
			} else if c.field == "" {
				args = append(args, tsArgText(tree, c))
			}
		case "argument":
			args = append(args, tsArgText(tree, c))
		case "background_marker":
			if mt := markerTail(tree.text(c)); len(mt) > 0 {
				bg = mt[len(mt)-1]
			}
		default:
			for _, gc := range c.children {
				collect(gc)
			}
		}
	}
	for _, c := range n.children {
		collect(c)
	}
	tail = append(tail, bg)
	if bg == "" {
		tail = tail[:len(tail)-1]
	}
	return fmt.Sprintf(
		"%sS want=%q conds=%q cmd=%q args=%q tail=%q",
		strings.Repeat("  ", depth),
		strings.Join(want, ""), strings.Join(conds, " "), cmd,
		fmt.Sprintf("%q", args), strings.Join(tail, "+"))
}

func tsArgText(tree *tsTree, n *tsNode) string {
	var parts []string
	var walk func(c *tsNode)
	walk = func(c *tsNode) {
		switch c.kind {
		case "unquoted_fragment":
			parts = append(parts, tree.text(c))
		case "quoted_fragment":
			inner := tree.text(c)
			inner = strings.TrimPrefix(inner, "'")
			inner = strings.TrimSuffix(inner, "'")
			parts = append(parts, strings.ReplaceAll(inner, "''", "'"))
		default:
			for _, gc := range c.children {
				walk(gc)
			}
		}
	}
	walk(n)
	return strings.Join(parts, "")
}

// markerTail extracts the canonical tail fields from a marker token's
// text: "do", "bg", or "bg=name", in that order, dropping any trailing
// comment.
func markerTail(text string) []string {
	// A glued comment ('&#note') never yields a bare '#' field, so cut
	// the comment off before splitting into fields.
	text, _, _ = strings.Cut(text, "#")
	var do, named bool
	name := ""
	for _, f := range strings.Fields(text) {
		switch {
		case f == "do" && !do:
			do = true
		case strings.HasPrefix(f, "&") && !named:
			named = true
			name = strings.TrimPrefix(f, "&")
		}
	}
	var tail []string
	if do {
		tail = append(tail, "do")
	}
	if named {
		if name != "" {
			tail = append(tail, "bg="+name)
		} else {
			tail = append(tail, "bg")
		}
	}
	return tail
}

func TestTreeSitterCompat(t *testing.T) {
	cli, err := exec.LookPath("tree-sitter")
	if err != nil {
		t.Fatalf("tree-sitter CLI not found on PATH: %v", err)
	}

	// Build the parser once, serially: concurrent CLI invocations would
	// each compile parser.c and the combined memory spike gets the test
	// binary killed.
	warm := exec.Command(cli, "parse", filepath.Join("testdata", "statements.txtar"))
	warm.Dir = "tree-sitter"
	if err := warm.Run(); err != nil {
		t.Fatalf("tree-sitter warm-up parse: %v", err)
	}

	fixtures, err := filepath.Glob(filepath.Join("tree-sitter", "testdata", "*.txtar"))
	if err != nil {
		t.Fatal(err)
	}
	extra, err := filepath.Glob(filepath.Join("scripttest", "testdata", "*.txtar"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range extra {
		fixtures = append(fixtures, f)
	}
	if len(fixtures) == 0 {
		t.Fatal("no fixtures found")
	}

	for _, fixture := range fixtures {
		fixture := fixture
		if strings.Contains(fixture, "malformed") {
			continue // covered with explicit expectations below
		}
		t.Run(filepath.Base(fixture), func(t *testing.T) {
			ar, err := txtar.ParseFile(fixture)
			if err != nil {
				t.Fatal(err)
			}

			raw, err := os.ReadFile(fixture)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(cli, "parse", abs(t, fixture))
			cmd.Dir = "tree-sitter"
			cmd.Stderr = os.Stderr
			// The CLI's stdout is bounded: a pathological GLR expansion
			// would otherwise be buffered whole and blow up the process.
			pipe, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			limited := io.LimitReader(pipe, 8<<20)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			treeOut, readErr := io.ReadAll(limited)
			if len(treeOut) == 8<<20 || readErr != nil {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatalf("tree-sitter output failed or exceeded the 8MiB cap for %s (read: %v)", fixture, readErr)
			}
			if err := cmd.Wait(); err != nil {
				var ee *exec.ExitError
				if !errors.As(err, &ee) {
					t.Fatalf("tree-sitter parse %s: %v\n%s", fixture, err, treeOut)
				}
			}
			source := string(raw)
			tree := parseTSExpr(t, string(treeOut), source)

			wantDump := dumpGoFixture(ar)
			gotDump := tsFixtureDump(t, tree, string(ar.Comment))
			if strings.Join(wantDump, "\n") != strings.Join(gotDump, "\n") {
				t.Errorf("interpretations disagree for %s\n--- go ---\n%s\n--- tree-sitter ---\n%s",
					fixture, strings.Join(wantDump, "\n"), strings.Join(gotDump, "\n"))
			}
		})
	}
}

func abs(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// TestTreeSitterCompatCombos sweeps the systematic combination space the
// fixtures cover only by example: outcome prefixes × conditions × leading
// arguments × statement bodies × trailing markers × trailing comments.
// Every combination line is parsed by the Go parser first; lines the Go
// parser rejects belong to the divergence suite, not this sweep, so only
// accepted lines enter the fixture (a trailing do is closed with end).
// The generated script is parsed once through the same tree-sitter dump
// pipeline as the fixtures and the two interpretations must agree line
// for line.
func TestTreeSitterCompatCombos(t *testing.T) {
	cli, err := exec.LookPath("tree-sitter")
	if err != nil {
		t.Fatalf("tree-sitter CLI not found on PATH: %v", err)
	}

	prefixes := []string{"", "!", "?"}
	conds := []string{"", "[GOOS:linux]", "[!root]"}
	leads := []string{"", "'lit' ", "'a'b "}
	bodies := []string{"echo x", "echo", "echo 'q y'", "[]a"}
	tails := []string{"", " &", " &first", " do", " do &last", " &first do"}
	comments := []string{"", " # note"}

	var script strings.Builder
	accepted := 0
	for _, p := range prefixes {
		for _, c := range conds {
			for _, l := range leads {
				for _, b := range bodies {
					for _, tl := range tails {
						for _, cm := range comments {
							line := p + " " + c + " " + l + b + tl + cm
							line = strings.Join(strings.Fields(line), " ")
							st, err := parseStmt("sweep", accepted+1, 0, line)
							if err != nil {
								// Runtime-rejected combinations are the
								// divergence suite's business.
								continue
							}
							script.WriteString(line + "\n")
							accepted++
							if st.opensBlock {
								script.WriteString("end\n")
							}
						}
					}
				}
			}
		}
	}
	if accepted < 200 {
		t.Fatalf("combination sweep collapsed to %d lines; the space is broken", accepted)
	}
	t.Logf("combination sweep: %d accepted lines", accepted)

	tmp := t.TempDir()
	path := filepath.Join(tmp, "combos.txtar")
	ar := &txtar.Archive{Comment: []byte(script.String())}
	if err := os.WriteFile(path, txtar.Format(ar), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(cli, "parse", abs(t, path))
	cmd.Dir = "tree-sitter"
	cmd.Stderr = os.Stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	limited := io.LimitReader(pipe, 8<<20)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	treeOut, readErr := io.ReadAll(limited)
	if len(treeOut) == 8<<20 || readErr != nil {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("combo sweep output failed or exceeded the 8MiB cap (read: %v)", readErr)
	}
	if err := cmd.Wait(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("tree-sitter parse %s: %v\n%s", path, err, treeOut)
		}
	}
	tree := parseTSExpr(t, string(treeOut), script.String())

	var wantDump []string
	walkGoLines(strings.Split(strings.TrimSuffix(script.String(), "\n"), "\n"), 0, new(int), &wantDump)
	wantDump = append([]string{"SCRIPT"}, wantDump...)
	gotDump := tsFixtureDump(t, tree, script.String())
	if strings.Join(wantDump, "\n") != strings.Join(gotDump, "\n") {
		t.Errorf("combination sweep disagrees\n--- go ---\n%s\n--- tree-sitter ---\n%s",
			strings.Join(wantDump, "\n"), strings.Join(gotDump, "\n"))
	}
}

// TestTreeSitterCompatDivergences pins the sanctioned differences on
// malformed input: places where the Go parser reports an error that
// tree-sitter represents structurally instead. tree-sitter folds runs of
// broken lines into one ERROR region, so the expectations name the
// region coverage rather than per-line shapes.
func TestTreeSitterCompatDivergences(t *testing.T) {
	cli, err := exec.LookPath("tree-sitter")
	if err != nil {
		t.Fatalf("tree-sitter CLI not found on PATH: %v", err)
	}

	script := `! ? echo duplicated
[!] empty-condition
!
[root]
echo 'unterminated
end extra
end
`
	raw, err := os.ReadFile(filepath.Join("tree-sitter", "testdata", "malformed.txtar"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != script {
		t.Fatalf("malformed fixture drifted from the divergence table:\n%s", raw)
	}
	tmp := t.TempDir()
	path := filepath.Join(tmp, "divergences.txtar")
	if err := os.WriteFile(path, []byte(script), 0o666); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cli, "parse", path)
	cmd.Dir = "tree-sitter"
	cmd.Stderr = os.Stderr
	treeOut, err := cmd.Output()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("tree-sitter parse: %v\n%s", err, treeOut)
	}
	tree := parseTSExpr(t, string(treeOut), script)

	// Record the shape of every line: the node kind starting there, or
	// ERROR-region coverage for rows swallowed by a recovery region.
	shape := map[int]string{}
	var walk func(n *tsNode)
	walk = func(n *tsNode) {
		switch n.kind {
		case "statement":
			prefixes := 0
			cmdText := ""
			for _, c := range n.children {
				if c.kind == "outcome_prefix" {
					prefixes++
				}
				if c.field == "command" {
					cmdText = tsArgText(tree, c)
				}
			}
			shape[n.startRow+1] = fmt.Sprintf("statement prefixes=%d cmd=%q", prefixes, cmdText)
		case "condition":
			// A condition inside a statement is part of the statement's
			// shape; a bare one (recovered) names its own line.
			if !strings.HasPrefix(shape[n.startRow+1], "statement") {
				shape[n.startRow+1] = "condition node"
			}
		case "ERROR", "MISSING":
			endRow := n.startRow + strings.Count(tree.text(n), "\n")
			for row := n.startRow + 1; row <= endRow; row++ {
				if shape[row+1] == "" {
					shape[row+1] = n.kind + " region"
				}
			}
			if shape[n.startRow+1] == "" {
				shape[n.startRow+1] = n.kind + " region"
			}
		}
		for _, c := range n.children {
			walk(c)
		}
	}
	walk(tree.root)

	goLines := strings.Split(strings.TrimSuffix(script, "\n"), "\n")
	for i, line := range goLines {
		lineno := i + 1
		_, err := parseStmt("divergences", lineno, 0, line)
		var goShape string
		switch {
		case err == errEndBlock:
			goShape = "ERR unexpected end"
		case err != nil:
			goShape = "ERR " + err.Error()
		default:
			goShape = "parsed"
		}

		var wantTSShape string
		switch lineno {
		case 1:
			wantTSShape = "statement prefixes=2 cmd=\"echo\"" // Go: duplicated prefix error
		case 2:
			wantTSShape = "statement prefixes=0 cmd=\"empty-condition\"" // Go: empty condition error
		case 3:
			wantTSShape = "statement prefixes=0 cmd=\"!\"" // Go: missing command error
		case 4:
			wantTSShape = "condition node" // Go: missing command error
		case 5:
			wantTSShape = "ERROR region" // Go: unterminated quote error
		case 6:
			wantTSShape = `statement prefixes=0 cmd="extra"` // Go: tokens around 'end' error
		case 7:
			wantTSShape = `statement prefixes=0 cmd="end"` // Go: unexpected end error
		default:
			wantTSShape = ""
		}
		if got := shape[lineno]; got != wantTSShape {
			t.Errorf("line %d (%q): go=%q tree-sitter=%q; want %q",
				lineno, line, goShape, got, wantTSShape)
		}
	}
}
