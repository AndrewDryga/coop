package sessionsvc

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The companion checkout, the submodule clone, the review scratch and the retained review candidate
// each detach HEAD at a commit. They do it through forkspace.GitDetachHead, which opens the Git
// view first: `update-ref --no-deref HEAD <commit>` leaves a HEAD file that already holds the commit
// unwritten, and a newer HEAD in the view would then win and hand its branch to the reset that
// follows (forkspace TestHeadWritersKeepTheirBranchesWhenTheWriteChangesNothing runs that state).
// A call here that passes `--no-deref` and `HEAD` to Git itself skips that step.
func TestHeadIsDetachedOnlyThroughForkspace(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	detaches := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		set := token.NewFileSet()
		parsed, err := parser.ParseFile(set, file, source, 0)
		if err != nil {
			t.Fatal(err)
		}
		// Two neighbouring string literals, in a call's arguments or in a list of them.
		var previous string
		var previousEnd token.Pos
		ast.Inspect(parsed, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok {
				if selector, ok := call.Fun.(*ast.SelectorExpr); ok && selector.Sel.Name == "GitDetachHead" {
					detaches++
				}
			}
			literal, ok := node.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			value, err := strconv.Unquote(literal.Value)
			if err != nil {
				return true
			}
			between := ""
			if previousEnd.IsValid() && literal.Pos() > previousEnd {
				between = string(source[set.Position(previousEnd).Offset:set.Position(literal.Pos()).Offset])
			}
			if previous == "--no-deref" && value == "HEAD" && strings.TrimSpace(between) == "," {
				t.Errorf("%s writes HEAD with update-ref --no-deref itself; use forkspace.GitDetachHead",
					set.Position(literal.Pos()))
			}
			previous, previousEnd = value, literal.End()
			return true
		})
	}
	// Fails when the calls move or change name, so this test cannot pass by finding nothing.
	if detaches != 4 {
		t.Errorf("found %d forkspace.GitDetachHead calls; want the 4 this test names", detaches)
	}
}
