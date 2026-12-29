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
// is withheld. Before you add a function here or raise its number of reads, make sure that the new one cannot
// be such a copy. The scan knows the functions that open a store and the literal names of its folder and of
// Git LFS's program. It cannot see a name put together from pieces, or a store passed on in a variable.
var lfsStoreReaders = map[string]struct {
	reads int
	why   string
}{
	"lfs_sources.go:each":                {3, "The gate itself."},
	"lfs_storage.go:openLFSStores":       {2, "Opens the project's stores for the gate and for DehydrateLFSFiles."},
	"lfs_storage.go:openDefaultLFSStore": {2, "Opens the project's default store for the gate."},
	"lfs_storage.go:openLandedLFS":       {3, "Opens the project's store to write what a fork brings."},
	"lfs_storage.go:object":              {1, "The path of one payload in an opened store."},
	"lfs.go:lfsMetadataObjectPath":       {2, "The path of one payload in the default store."},

	"lfs.go:CopyLandedLFS":                                                  {2, "Reads the fork's store and writes the project's."},
	"lfs.go:WithholdAbsentLFS":                                              {1, "Only asks what the box's own copy holds."},
	"lfs_withheld.go:Save":                                                  {1, "Only asks what the box's own copy holds."},
	"lfs_fork_pointers.go:listForkPointers":                                 {1, "Only asks what the fork holds."},
	"lfs_storage.go:givenLFSFolders":                                        {1, "The folders of the project's stores. The callers only ask whether they hold anything."},
	"lfs_sizes.go:check":                                                    {1, "Only asks for the size of a payload."},
	"lfs_withheld.go:waitsLocked":                                           {1, "Only asks whether the project holds a payload."},
	"lfs.go:fillNewFork":                                                    {1, "Writes the fork's store. The project's payloads come from the gate."},
	"lfs.go:DehydrateLFSFiles":                                              {1, "Writes the project's store."},
	"lfs.go:DehydrateForkLFSFiles":                                          {1, "Writes the fork's store."},
	"lfs.go:CopyRebaseTargetLFS":                                            {1, "Opens the destination's store. The payloads come from the gate."},
	"lfs.go:CopyLFSObjects":                                                 {1, "Opens the destination's store. The payloads come from the gate."},
	"lfs.go:PublishChangedLFS":                                              {1, "Opens the destination's store. The payloads come from the gate."},
	"lfs.go:hydrateLFS":                                                     {2, "Opens the destination's store. The payloads come from the gate."},
	"lfs.go:ensureLFSObject":                                                {1, "Writes the destination's store. The payloads come from the gate."},
	"lfs.go:VerifyLFS":                                                      {2, "Compares a checkout with its own store."},
	"lfs.go:DropViewLFSPayloads":                                            {1, "Empties the store of co:op's own Git view."},
	"internal/forkctl/merge.go:fastForward":                                 {1, "Names the store in a message."},
	"internal/sessionsvc/checkpoint_repository.go:checkpointLFSPath":        {1, "The path of one payload in a session's own copy."},
	"internal/sessionsvc/review_scan.go:scanReviewLFS":                      {1, "Scans a payload in the review's own copy."},
	"check_copy.go:seedWorkingStore":                                        {3, "Copies what the checkout's own commit names into a private copy, and asks the record itself: the store it reads can be a module's."},
	"internal/sessionsvc/companion_snapshot.go:sharedCompanionFile":         {1, "Tells a store's paths from others."},
	"internal/workerconnector/publication.go:pushLFS":                       {1, "Runs git lfs push in a worker's own copy of the repository."},
	"internal/workerconnector/job_sources.go:fetchLFS":                      {2, "Runs git lfs fetch in a worker's own copy of the repository."},
	"internal/box/gitsettings.go:package-level":                             {1, "The folder names of a Git folder."},
	"internal/workerconnector/job_source_reuse.go:stagedImmutablePayload":   {1, "Tells a store's paths from others."},
	"lfs_storage.go:openForkLFSStores":                                      {2, "Opens the stores inside a fork's own Git folder."},
	"lfs.go:looksLikeLFSPointer":                                            {1, "A word in a pointer."},
	"gitcommand.go:nonRecursiveGitArgs":                                     {1, "The name of a Git command."},
	"internal/sessionsvc/checkpoint_repository.go:writePortableRepository":  {2, "Names members of a saved session. It reads the session's own copy, or the project's store for what the person sends to a worker, and refuses what the record withholds."},
	"internal/sessionsvc/checkpoint_repository.go:readCheckpointRepository": {1, "The name of a member of a saved session."},
	"internal/cli/cli.go:package-level":                                     {2, "The name of a coop command."},
	"internal/cli/cli.go:dispatch":                                          {1, "The name of a coop command."},
	"internal/cli/cli.go:familyVerbs":                                       {1, "The name of a coop command."},
	"internal/cli/completion.go:completionCandidatesFor":                    {1, "The name of a coop command."},
	"internal/cli/help.go:package-level":                                    {2, "The name of a coop command."},
	"lfs.go:visitLFSBlobs":                                                  {1, "The value of an attribute."},
}

func TestProjectLFSStoresAreReadInOnePlace(t *testing.T) {
	names := []string{"openLFSStores", "openDefaultLFSStore", "openLFSMetadata", "openLandedLFS", "openForkLFSStores", "lfsStoredObject", "lfsMetadataObjectPath"}
	found := map[string]int{}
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
				case *ast.BasicLit:
					text, _ := strconv.Unquote(node.Value)
					reads = node.Kind == token.STRING && (text == "lfs" || text == "git-lfs" || strings.HasPrefix(text, "lfs/") || strings.Contains(text, "/lfs/"))
				}
				if reads {
					found[strings.TrimPrefix(filepath.ToSlash(path), "internal/forkspace/")+":"+name]++
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for site, reads := range found {
		if reads > lfsStoreReaders[site].reads {
			t.Errorf("%s names a Git LFS store %d times, not %d: take the payloads from an LFSSource", site, reads, lfsStoreReaders[site].reads)
		}
	}
	for site, reader := range lfsStoreReaders {
		if found[site] < reader.reads || reader.reads == 0 {
			t.Errorf("%s names a Git LFS store %d times, not %d: correct its entry", site, found[site], reader.reads)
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
	if err := changeWithheldLFS(t.Context(), linked, func(withheld map[string][]string) error {
		withheld[hash] = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{repo, linked} {
		if withheld, err := readWithheldLFS(t.Context(), dir); err != nil || !withheld.has(hash) {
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
	}); err == nil || !strings.Contains(err.Error(), "cannot read which Git LFS files") {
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
	open, err := OpenWithheldLFS(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, step := range []struct {
		change func(map[string][]string) error
		want   [2]bool
	}{
		{func(withheld map[string][]string) error { return nil }, [2]bool{false, false}},
		{func(withheld map[string][]string) error { withheld[first] = nil; return nil }, [2]bool{true, false}},
		{func(withheld map[string][]string) error { withheld[second] = nil; return nil }, [2]bool{true, true}},
		{func(withheld map[string][]string) error { delete(withheld, first); return nil }, [2]bool{false, true}},
		{func(withheld map[string][]string) error { delete(withheld, second); return nil }, [2]bool{false, false}},
	} {
		if err := changeWithheldLFS(t.Context(), repo, step.change); err != nil {
			t.Fatal(err)
		}
		for i, oid := range []string{first, second} {
			if got, err := open.Withholds(t.Context(), oid); err != nil || got != step.want[i] {
				t.Errorf("payload %d is withheld: %t, %v, want %t", i, got, err, step.want[i])
			}
		}
	}
}
