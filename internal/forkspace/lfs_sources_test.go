package forkspace

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// lfsStoreReaders is every function that reaches a Git LFS store by itself. A payload that goes from a
// project's store toward a box must come through LFSSource, which asks which commit names it and whether it
// is withheld. Before you add a function here, make sure that it cannot be such a copy.
var lfsStoreReaders = map[string]string{
	"lfs_sources.go:each":                "The gate itself.",
	"lfs_storage.go:openLFSStores":       "Opens the project's stores for the gate and for DehydrateLFSFiles.",
	"lfs_storage.go:openDefaultLFSStore": "Opens the project's default store for the gate.",
	"lfs_storage.go:openLandedLFS":       "Opens the project's store to write what a fork brings.",
	"lfs_storage.go:object":              "The path of one payload in an opened store.",
	"lfs.go:lfsMetadataObjectPath":       "The path of one payload in the default store.",

	"lfs.go:CopyLandedLFS":                  "Reads the fork's store and writes the project's.",
	"lfs.go:WithholdAbsentLFS":              "Only asks what the box's own copy holds.",
	"lfs.go:fillNewFork":                    "Writes the fork's store. The project's payloads come from the gate.",
	"lfs.go:DehydrateLFSFiles":              "Writes the project's store.",
	"lfs.go:DehydrateForkLFSFiles":          "Writes the fork's store.",
	"lfs.go:CopyRebaseTargetLFS":            "Opens the destination's store. The payloads come from the gate.",
	"lfs.go:CopyLFSObjects":                 "Opens the destination's store. The payloads come from the gate.",
	"lfs.go:PublishChangedLFS":              "Opens the destination's store. The payloads come from the gate.",
	"lfs.go:hydrateLFS":                     "Opens the destination's store. The payloads come from the gate.",
	"lfs.go:ensureLFSObject":                "Writes the destination's store. The payloads come from the gate.",
	"lfs.go:VerifyLFS":                      "Compares a checkout with its own store.",
	"lfs.go:DropViewLFSPayloads":            "Empties the store of co:op's own Git view.",
	"internal/forkctl/merge.go:fastForward": "Names the store in a message.",
	"internal/sessionsvc/checkpoint_repository.go:checkpointLFSPath": "The path of one payload in a session's own copy.",
	"internal/sessionsvc/review_scan.go:scanReviewLFS":               "Scans a payload in the review's own copy.",
	"check_copy.go:seedWorkingStore": "Copies what the checkout's own commit names into a private copy, " +
		"and asks the record itself: the store it reads can be a module's.",
}

func TestProjectLFSStoresAreReadInOnePlace(t *testing.T) {
	names := []string{"openLFSStores", "openDefaultLFSStore", "openLFSMetadata", "openLandedLFS", "openForkLFSStores", "lfsStoredObject", "lfsMetadataObjectPath"}
	found := map[string]bool{}
	err := walkGitSources(filepath.Join("..", ".."), func(path string, data []byte) error {
		file, err := parser.ParseFile(token.NewFileSet(), path, data, 0)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			name := "package-level"
			if function, ok := decl.(*ast.FuncDecl); ok {
				name = function.Name.Name
			}
			ast.Inspect(decl, func(node ast.Node) bool {
				reads := false
				switch node := node.(type) {
				case *ast.CallExpr:
					if called, ok := node.Fun.(*ast.Ident); ok {
						reads = slices.Contains(names, called.Name)
					}
					if called, ok := node.Fun.(*ast.SelectorExpr); ok && called.Sel.Name == "Join" {
						reads = slices.ContainsFunc(node.Args, func(arg ast.Expr) bool {
							text, ok := arg.(*ast.BasicLit)
							return ok && text.Value == `"lfs"`
						})
					}
				case *ast.BasicLit:
					text, _ := strconv.Unquote(node.Value)
					reads = node.Kind == token.STRING && strings.Contains(text, "lfs/objects")
				}
				if reads {
					found[strings.TrimPrefix(filepath.ToSlash(path), "internal/forkspace/")+":"+name] = true
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for site := range found {
		if lfsStoreReaders[site] == "" {
			t.Errorf("%s reads a Git LFS store: take the payloads from an LFSSource", site)
		}
	}
	for site := range lfsStoreReaders {
		if !found[site] {
			t.Errorf("%s no longer reads a Git LFS store: remove its entry", site)
		}
	}
}

// The worktrees of one project share its Git LFS store, so what a land in one withholds, the others do too.
// A record that cannot be read gives nothing.
func TestWithheldPayloadsAreOneRecordForAllWorktrees(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, git := gitrepo.NewCommitted(t)
	linked := filepath.Join(t.TempDir(), "linked")
	git("worktree", "add", "-q", "-b", "linked", linked)
	hash := strings.Repeat("ab", 32)
	if err := changeWithheldLFS(t.Context(), linked, func(withheld map[string]bool) error {
		withheld[hash] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{repo, linked} {
		if withheld, err := readWithheldLFS(dir); err != nil || !withheld[hash] {
			t.Fatalf("%s withholds %v, %v", dir, withheld, err)
		}
	}

	project, err := withheldLFSProject(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(StateDir(project), withheldLFSName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	sources := newLFSSources([]LFSSource{ProjectLFS(repo, GitOut(repo, "rev-parse", "HEAD"))})
	defer sources.close()
	if _, _, err := sources.each(t.Context(), LFSPointer{OID: hash}, func(landedLFS) (bool, error) {
		return false, errors.New("read the project's store")
	}); err == nil || !strings.Contains(err.Error(), "read which Git LFS payloads") {
		t.Fatalf("with an unreadable record = %v", err)
	}
}

// A payload of the project goes out only for a hash that the commits of the source name.
func TestProjectLFSGivesOnlyWhatItsCommitsName(t *testing.T) {
	project, git := gitrepo.NewCommitted(t)
	first := GitOut(project, "rev-parse", "HEAD")
	const payload = "a picture"
	pointer := lfsTestPointer(payload)
	for name, data := range map[string]string{
		".gitattributes": "*.bin filter=lfs -text\n", "a.bin": string(pointer.data),
		filepath.Join(".git", lfsMetadataObjectPath(pointer.OID)): payload,
	} {
		path := filepath.Join(project, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".gitattributes", "a.bin")
	git("commit", "-qm", "picture")
	for commit, want := range map[string]bool{first: false, GitOut(project, "rev-parse", "HEAD"): true} {
		sources := newLFSSources([]LFSSource{ProjectLFS(project, commit)})
		if _, ok, err := sources.find(t.Context(), pointer); err != nil || ok != want {
			t.Errorf("at %s the project gives the payload = %v, %v, want %v", commit, ok, err, want)
		}
		sources.close()
	}
}

// A land adds to the record while a session holds it open.
func TestOpenWithheldLFSSeesLaterChanges(t *testing.T) {
	repo, _ := gitrepo.New(t)
	open, err := OpenWithheldLFS(repo)
	if err != nil {
		t.Fatal(err)
	}
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, step := range []struct {
		change func(map[string]bool) error
		want   [2]bool
	}{
		{func(withheld map[string]bool) error { return nil }, [2]bool{false, false}},
		{func(withheld map[string]bool) error { withheld[first] = true; return nil }, [2]bool{true, false}},
		{func(withheld map[string]bool) error { withheld[second] = true; return nil }, [2]bool{true, true}},
		{func(withheld map[string]bool) error { delete(withheld, first); return nil }, [2]bool{false, true}},
		{func(withheld map[string]bool) error { delete(withheld, second); return nil }, [2]bool{false, false}},
	} {
		if err := changeWithheldLFS(t.Context(), repo, step.change); err != nil {
			t.Fatal(err)
		}
		for i, oid := range []string{first, second} {
			if got, err := open.Withholds(oid); err != nil || got != step.want[i] {
				t.Errorf("payload %d is withheld: %t, %v, want %t", i, got, err, step.want[i])
			}
		}
	}
}
