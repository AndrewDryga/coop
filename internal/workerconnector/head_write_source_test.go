package workerconnector

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The incremental checkout ends with `update-ref --no-deref HEAD <commit>` on the job's own Git
// directory (job_incremental_checkout.go). That write is right only while no Git view of the
// directory holds a newer HEAD: update-ref leaves a HEAD file that already holds the commit
// unwritten, and a view opened later would then put its own HEAD back (forkspace
// TestHeadWritersKeepTheirBranchesWhenTheWriteChangesNothing runs that state). A view's HEAD is
// newer only after a command under the view wrote it: a rebase, a branch switch, a detach.
//
// This package runs its Git through sourceGitCommand, on the directory itself, and calls forkspace
// only for the helpers listed here. None of them writes HEAD. A new forkspace call has to be read
// for that before it joins the list; one that does write HEAD under a view means the checkout's
// last write must go through forkspace.GitDetachHead.
func TestJobCheckoutUsesNoForkspaceCallThatWritesHead(t *testing.T) {
	allowed := []string{
		"CheckoutIndexFiles", "CopyLFSObjects", "Filesystem", "Gitlinks", "HydrateLFS", "LFSPointer", "MatchesGitBlob",
		"MeasureFilesystem", "PathsWithCheckoutAttributes", "RunLFSStatus", "SubmoduleDirectory", "TrustedGitCommand",
		"VerifyLFS", "VisitGitRecords", "VisitLFSPointers",
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := selector.X.(*ast.Ident); ok && pkg.Name == "forkspace" {
				seen++
				if !slices.Contains(allowed, selector.Sel.Name) {
					t.Errorf("%s calls forkspace.%s, which this test has not read for a HEAD write under a Git view", file, selector.Sel.Name)
				}
			}
			return true
		})
	}
	if seen == 0 {
		t.Fatal("found no forkspace call: the scan reads nothing")
	}
}
