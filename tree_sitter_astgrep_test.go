// The ast-grep integration: the showcase rules under
// tree-sitter/.ast-grep restrict commands over the testscript grammar
// (`sh -c ...` shell escapes, [root] gates). This test builds the
// parser library from the committed sources, materializes every case
// in tree-sitter/.ast-grep/tests/*.txtar as a script, runs
// `ast-grep scan --json` over it with tree-sitter/sgconfig.yml, and
// asserts that invalid cases report their rule while valid cases
// report nothing. Both CLIs are part of the development environment;
// their absence fails the test rather than skipping it.

package testscript

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/txtar"
)

func astGrepBinary() (string, error) {
	// nixpkgs installs the scanner binary under either name.
	for _, name := range []string{"ast-grep", "sg"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", exec.ErrNotFound
}

func TestASTGrepRules(t *testing.T) {
	grep, err := astGrepBinary()
	if err != nil {
		t.Fatalf("ast-grep CLI not found on PATH: %v", err)
	}
	cli, err := exec.LookPath("tree-sitter")
	if err != nil {
		t.Fatalf("tree-sitter CLI not found on PATH: %v", err)
	}

	tmp := t.TempDir()

	// Compile the parser library from the checked-out sources so the
	// rules always run against the current grammar, not a cached build.
	lib := filepath.Join(tmp, "parser.so")
	build := exec.Command(cli, "build", "--output", lib)
	build.Dir = "tree-sitter"
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("tree-sitter build: %v\n%s", err, out)
	}

	rules, err := filepath.Abs(filepath.Join("tree-sitter", ".ast-grep", "rules"))
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(tmp, "sgconfig.yml")
	cfg := "ruleDirs:\n" +
		"  - " + rules + "\n" +
		"customLanguages:\n" +
		"  testscript:\n" +
		"    libraryPath: " + lib + "\n" +
		"    languageSymbol: tree_sitter_testscript\n" +
		"    extensions:\n" +
		"      - txtar\n"
	if err := os.WriteFile(config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	globs, err := filepath.Glob(filepath.Join("tree-sitter", ".ast-grep", "tests", "*.txtar"))
	if err != nil {
		t.Fatal(err)
	}
	if len(globs) == 0 {
		t.Fatal("no ast-grep case fixtures found under tree-sitter/.ast-grep/tests")
	}
	cases := 0
	for _, fixture := range globs {
		ar, err := txtar.ParseFile(fixture)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range ar.Files {
			name := file.Name
			rule, kind, ok := strings.Cut(name, "/")
			if !ok || (kind != "valid" && kind != "invalid") {
				t.Fatalf("%s: case name %q must be <rule-id>/valid or <rule-id>/invalid", fixture, name)
			}
			cases++
			t.Run(name, func(t *testing.T) {
				script := filepath.Join(tmp, strings.ReplaceAll(name, "/", "-")+".txtar")
				if err := os.WriteFile(script, file.Data, 0o644); err != nil {
					t.Fatal(err)
				}
				// ast-grep scan exits non-zero when an error-level rule
				// matches; the JSON output carries the findings either
				// way. Custom languages must be opted in explicitly.
				scan := exec.Command(grep, "scan", "-c", config,
					"--custom-languages", "allow", "--json", script)
				out, err := scan.Output()
				if kind == "invalid" {
					if !strings.Contains(string(out), rule) {
						t.Errorf("expected a %q finding, got err=%v output=%q", rule, err, string(out))
					}
				} else {
					if err != nil {
						t.Fatalf("ast-grep scan on a valid case failed: %v\n%s", err, out)
					}
					if trimmed := strings.TrimSpace(string(out)); trimmed != "" && trimmed != "[]" {
						t.Errorf("expected no findings, got %q", trimmed)
					}
				}
			})
		}
	}
	if cases < 4 {
		t.Fatalf("combination of case fixtures collapsed to %d cases", cases)
	}
}
