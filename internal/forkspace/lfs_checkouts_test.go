package forkspace

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// gitLFSStaysOut is what a statement that makes Git write files names, when the person's own Git LFS fills
// none of them. Each stops the filter: with GIT_LFS_SKIP_SMUDGE, or with no config that sets it up.
var gitLFSStaysOut = []string{
	"CheckoutEnv()", "IndependentGitEnv()", // see TestCheckoutEnvironmentsStopGitLFS
	"forkGitOut(",                                                        // CheckoutEnv
	"runSessionCompanionGitContext(", "sessionCompanionCheckoutGitEnv()", // no global or system config
	"runSourceGit(", "sourceGitCommand(", // a worker's private source, with GIT_LFS_SKIP_SMUDGE
}

// otherCheckouts is every other such statement, by function. needs is what the function must still say.
var otherCheckouts = map[string]struct{ why, needs string }{
	"internal/forkspace/create.go:setupContext": {
		"A project that withholds nothing keeps Git LFS's own copy, and starts over when that changes meanwhile.", "env = CheckoutEnv()"},
	"internal/forkspace/git.go:GitCloneContext":                       {"Its callers are sites of their own.", "env []string"},
	"internal/forkspace/gitview.go:GitSwitchBranch":                   {"Its callers are sites of their own.", "env []string"},
	"internal/forkspace/staged_writable.go:checkoutStagedWritable":    {"Its closure gives every command the environment.", "GitCommandWithEnv(ctx, workspace, CheckoutEnv(), args...)"},
	"internal/forkctl/isolated_candidate.go:captureIsolatedCandidate": {"The arguments of the command below them.", "forkspace.IndependentGitEnv(), args...)"},
	"internal/forkctl/merge.go:rebaseForkOntoParent":                  {"The rebase of a fork, signed or not.", "env := append(forkspace.CheckoutEnv(), "},
	"internal/cli/doctor.go:doctorCheckClone":                         {"Clones doctor's own fixture, which has no Git LFS files.", "fixtureGit("},

	"internal/box/gitsettings.go:savableGitKey": {"Names of settings.", `case "branch":`},
	"internal/forkctl/merge.go:ForkMerge":       {"A word of co:op's command line.", `oneForkName("merge"`},
	"internal/loop/rebase.go:runRebasePass":     {"The name of a loop stage.", `"rebase"`},
	"internal/loop/report.go:leaveOperation":    {"Prints a command for the person.", "ui.ShellLine("},
	"internal/tasks/cmd.go:runDecisionBrowser":  {"A word of co:op's command line.", `runForkFrom(`},
}

// Git LFS runs inside each Git command that writes files, and copies payloads from every store the person's
// config names. In a folder that a box reads, that goes around LFSSource. The scan knows the Git commands by
// their literal names, so one built from variables needs a reader's eyes.
func TestGitWritesNoLFSFilesByItself(t *testing.T) {
	found := map[string]bool{}
	err := walkGitSources(filepath.Join("..", ".."), func(path string, data []byte) error {
		sites, err := checkoutSites(filepath.ToSlash(path), data)
		for site, function := range sites {
			found[site] = true
			if other, ok := otherCheckouts[site]; !ok {
				t.Errorf("%s: Git writes files here with the person's Git LFS. Give it CheckoutEnv", site)
			} else if !strings.Contains(function, other.needs) {
				t.Errorf("%s no longer says %s: %s", site, other.needs, other.why)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for site := range otherCheckouts {
		if !found[site] {
			t.Errorf("%s is gone: remove its entry", site)
		}
	}
}

// checkoutSites maps each function whose statement runs a file-writing Git command without a mark of
// gitLFSStaysOut to its source.
func checkoutSites(path string, source []byte) (map[string]string, error) {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, path, source, 0)
	if err != nil {
		return nil, err
	}
	text := func(node ast.Node) string {
		var out bytes.Buffer
		_ = format.Node(&out, set, node)
		return out.String()
	}
	sites := map[string]string{}
	for _, decl := range file.Decls {
		function, ok := decl.(*ast.FuncDecl)
		if !ok || function.Body == nil {
			continue
		}
		var within []ast.Node
		ast.Inspect(function.Body, func(node ast.Node) bool {
			if node == nil {
				within = within[:len(within)-1]
				return true
			}
			within = append(within, node)
			var args []ast.Expr
			switch node := node.(type) {
			case *ast.CallExpr:
				// These two only print a command for the person.
				if called := text(node.Fun); !strings.HasSuffix(called, "GoBackCommand") && !strings.HasSuffix(called, "ForkGitCommand") {
					args = node.Args
				}
			case *ast.CompositeLit:
				args = node.Elts
			}
			runs := writesFiles(args)
			if call, ok := node.(*ast.CallExpr); ok {
				called := text(call.Fun)
				runs = runs || strings.HasSuffix(called, "GitCloneContext") || strings.HasSuffix(called, "GitSwitchBranch")
			}
			if !runs {
				return true
			}
			statement := node
			for _, outer := range slices.Backward(within) {
				if _, ok := outer.(ast.Stmt); ok {
					statement = outer
					break
				}
			}
			marked := func(mark string) bool { return strings.Contains(text(statement), mark) }
			if !slices.ContainsFunc(gitLFSStaysOut, marked) {
				sites[path+":"+function.Name.Name] = text(function)
			}
			return true
		})
	}
	return sites, nil
}

// writesFiles reports whether args hold a Git command that writes working files.
func writesFiles(args []ast.Expr) bool {
	var words []string
	for _, arg := range args {
		word := ""
		if literal, ok := arg.(*ast.BasicLit); ok && literal.Kind == token.STRING {
			word, _ = strconv.Unquote(literal.Value)
		}
		words = append(words, word)
	}
	for i, word := range words {
		rest := words[i+1:]
		if slices.Contains(rest, "--no-checkout") {
			continue
		}
		switch word {
		case "clone", "checkout", "switch", "restore", "rebase", "merge", "cherry-pick", "checkout-index", "stash", "am":
			if len(rest) > 0 && !slices.Contains(rest, "--abort") {
				return true
			}
		case "reset":
			if slices.Contains(rest, "--hard") || slices.Contains(rest, "--merge") || slices.Contains(rest, "--keep") {
				return true
			}
		case "read-tree":
			if slices.Contains(rest, "-u") {
				return true
			}
		}
	}
	return false
}

// The scan must see the ways a new checkout could be written.
func TestCheckoutScanFindsNewCommands(t *testing.T) {
	for body, caught := range map[string]bool{
		`GitCommand(ctx, dir, "checkout", "--quiet", commit)`:                                true,
		`GitCommandWithEnv(ctx, dir, os.Environ(), "reset", "--hard", commit)`:               true,
		`args := []string{"-C", dir, "clone", source}; run(args)`:                            true,
		`run(append(sign, "rebase", "--onto", onto))`:                                        true,
		`GitSwitchBranch(ctx, dir, name, os.Environ())`:                                      true,
		`forkspace.GitCloneContext(ctx, a, b, nil)`:                                          true,
		`GitCommandWithEnv(ctx, dir, CheckoutEnv(), "reset", "--hard", commit)`:              false,
		`GitCommand(ctx, dir, "reset", "--soft", commit); GitCommand(ctx, dir, "read-tree")`: false,
		`GitCommand(ctx, dir, "clone", "--no-checkout", a, b)`:                               false,
	} {
		sites, err := checkoutSites("new.go", []byte("package p; func f() { "+body+" }"))
		if err != nil || (len(sites) == 1) != caught {
			t.Errorf("%s: found %v, %v", body, sites, err)
		}
	}
}

func TestCheckoutEnvironmentsStopGitLFS(t *testing.T) {
	for name, env := range map[string][]string{"CheckoutEnv": CheckoutEnv(), "IndependentGitEnv": IndependentGitEnv()} {
		if !slices.Contains(env, "GIT_LFS_SKIP_SMUDGE=1") {
			t.Errorf("%s lets Git LFS fill files", name)
		}
	}
}
