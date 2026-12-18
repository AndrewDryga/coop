package internal_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// productNameCard is the rule TestSentencesWriteTheNameCoOp checks.
const productNameCard = ".agent/kb/rules/docs-one-word-per-thing.md"

// capitalName is the old spelling as a whole word. A match followed by a hyphen and a capital is a
// wire format, such as the Coop-Task: trailer or an X-Coop-* header, and stays.
var capitalName = regexp.MustCompile(`\bCoop\b`)

// nameIsData are the Go string literals that may keep the capital: each is data another program or
// a stored object depends on, not a sentence.
var nameIsData = map[string]string{
	`Coop <coop@localhost>`:   "the Git identity co:op commits a job's sources and review candidates as",
	`=Coop`:                   "GIT_AUTHOR_NAME and GIT_COMMITTER_NAME of that same identity",
	`Coop empty workspace`:    "the fixed empty commit object, whose hash is part of the protocol",
	`Coop Eval`:               "the Git author of an evaluation trial's first commit",
	`Coop Test`:               "a test's Git author",
	`Coop Fixture`:            "a test's Git author",
	`Coop Live Test`:          "a live test's Git author",
	`Coop broker - account`:   "the account label Claude and Grok show for a brokered sign-in",
	`Coop credential broker`:  "the model provider name in Codex's config",
	`Coop private run broker`: "the common name of the run broker's certificate",
}

// gitUserName is a literal that is exactly the Git user.name co:op sets.
const gitUserName = `Coop`

// TestSentencesWriteTheNameCoOp is the check for productNameCard's first row: every sentence writes
// the name co:op, also at the start of one. It reads the Go string literals under internal/, cmd/
// and tools/, the templates and skills co:op writes into projects, and the docs pages, and fails on
// the capital spelling outside the data listed in nameIsData. Released CHANGELOG entries stay as
// they shipped, so only its Unreleased section is read.
func TestSentencesWriteTheNameCoOp(t *testing.T) {
	var found []string
	self, _ := filepath.Abs("product_name_test.go")
	for _, top := range []string{"internal", "cmd", "tools"} {
		err := filepath.WalkDir(filepath.Join("..", top), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			if abs, _ := filepath.Abs(path); abs == self {
				return nil // it names the word it looks for
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return nil // a fixture that is not Go on purpose
			}
			ast.Inspect(file, func(node ast.Node) bool {
				lit, ok := node.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				text, err := strconv.Unquote(lit.Value)
				if err != nil || text == gitUserName || !namesWithCapital(text, true) {
					return true
				}
				found = append(found, fset.Position(lit.Pos()).String()+": "+lit.Value)
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	pages := []string{"README.md", "MIGRATING.md", "CONTRIBUTING.md", "AGENTS.md", "docs", "site",
		"internal/scaffold/templates", "skills", ".agent/skills"}
	for _, top := range pages {
		err := filepath.WalkDir(filepath.Join("..", top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "casts" {
					return filepath.SkipDir // recordings of what an older build printed
				}
				return nil
			}
			switch filepath.Ext(path) {
			case ".md", ".1", ".html", ".txt", ".yaml", ".sh", "":
			default:
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(data), "\n") {
				if namesWithCapital(line, false) {
					found = append(found, strings.TrimPrefix(path, "../")+":"+strconv.Itoa(i+1)+": "+line)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	changelog, err := os.ReadFile(filepath.Join("..", "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(changelog), "\n## Unreleased\n")
	if !ok {
		t.Fatal("CHANGELOG.md has no Unreleased section")
	}
	unreleased, _, _ := strings.Cut(rest, "\n## ")
	for _, line := range strings.Split(unreleased, "\n") {
		if namesWithCapital(line, false) {
			found = append(found, "CHANGELOG.md (Unreleased): "+line)
		}
	}
	if len(found) > 0 {
		t.Errorf("write the name co:op in every sentence, also at the start of one (%s); data another program reads goes in nameIsData with why:\n%s",
			productNameCard, strings.Join(found, "\n"))
	}
}

// namesWithCapital reports whether text writes the capital spelling as a word, outside a wire format
// such as Coop-Task, and, for a Go literal, outside the data in nameIsData.
func namesWithCapital(text string, literal bool) bool {
	if literal {
		for data := range nameIsData {
			if strings.Contains(text, data) {
				return false
			}
		}
	}
	for _, at := range capitalName.FindAllStringIndex(text, -1) {
		rest := text[at[1]:]
		if len(rest) > 1 && rest[0] == '-' && rest[1] >= 'A' && rest[1] <= 'Z' {
			continue
		}
		return true
	}
	return false
}
