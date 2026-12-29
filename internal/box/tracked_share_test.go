package box

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func approveTracked(t *testing.T, repo, name string) {
	t.Helper()
	if err := ApproveTrackedFile(t.Context(), repo, name, "", func(HiddenFile) bool { return true }); err != nil {
		t.Fatalf("approve %s: %v", name, err)
	}
}

func trackedShareRepo(t *testing.T, files map[string]string) (string, func(...string)) {
	t.Helper()
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo, git := gitrepo.New(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		writeRepoFile(t, filepath.Join(repo, name), body)
	}
	git("add", "--", ".")
	git("commit", "-qm", "fixture")
	return repo, func(args ...string) { git(args...) }
}

func coverAt(t *testing.T, repo, name string) *Mount {
	t.Helper()
	// Some names have more letter-case spellings than one cover list holds on a Mac's disk.
	mounts, _, err := launchMounts(&config.Config{AllowCaseExposedSecrets: true}, repo, "/work")
	if err != nil {
		t.Fatal(err)
	}
	return withoutSpellings(find(mounts, "/work/"+name))
}

// withoutSpellings keeps a failure readable.
func withoutSpellings(m *Mount) *Mount {
	if m == nil {
		return nil
	}
	out := *m
	out.Spellings = nil
	return &out
}

// An approval names one path in one checkout, and only a built-in name can be answered for.
func TestTrackedShareReachesOnlyTheApprovedPath(t *testing.T) {
	repo, _ := trackedShareRepo(t, map[string]string{
		"trust/list.pem": "public\n", "trust/copy.pem": "public\n", "secrets/list.pem": "public\n",
		"ruled/list.pem": "public\n", ".coopignore": "ruled/*.pem\n", "plain.txt": "x\n",
		"big.pem": strings.Repeat("x", maxTrackedShareBytes+1),
	})
	writeRepoFile(t, filepath.Join(repo, "untracked.pem"), "public\n")
	if err := os.Symlink("list.pem", filepath.Join(repo, "trust/link.pem")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"secrets/list.pem", "ruled/list.pem", "plain.txt", "big.pem", "untracked.pem", "trust/link.pem", "trust/absent.pem", "trust", "../x.pem", ".git/x.pem"} {
		asked := false
		if err := ApproveTrackedFile(t.Context(), repo, name, "", func(HiddenFile) bool { asked = true; return true }); err == nil || asked {
			t.Errorf("%s: err = %v, asked = %v; want a refusal before the question", name, err, asked)
		}
	}
	approveTracked(t, repo, "trust/list.pem")
	cover := coverAt(t, repo, "trust/list.pem")
	if cover == nil || cover.Kind != Policy || !cover.RO || cover.Sum != composeDigest([]byte("public\n")) {
		t.Fatalf("approved file = %+v, want a read-only copy bound to its content", cover)
	}
	if m := coverAt(t, repo, "trust/copy.pem"); m == nil || m.Kind != Decoy {
		t.Errorf("the same bytes at another path = %+v, want hidden", m)
	}
	// The host's own tools still treat it as hidden.
	if hidden, err := NewShadowDecider(repo)("trust/list.pem"); err != nil || !hidden {
		t.Errorf("host decision = %v, %v; want hidden", hidden, err)
	}
	// A box can copy the checkout's marker, which names the approvals but grants none.
	marker, err := os.ReadFile(filepath.Join(repo, serviceApprovalMarker))
	if err != nil {
		t.Fatal(err)
	}
	other, git := gitrepo.New(t)
	writeRepoFile(t, filepath.Join(other, "trust/list.pem"), "public\n")
	writeRepoFile(t, filepath.Join(other, serviceApprovalMarker), string(marker))
	git("add", "trust")
	if m := coverAt(t, other, "trust/list.pem"); m == nil || m.Kind != Decoy {
		t.Errorf("another checkout with a copied marker = %+v, want hidden", m)
	}
	// .coopignore is the person's last word, also over an approval.
	writeRepoFile(t, filepath.Join(repo, "trust/.coopignore"), "list.pem\n")
	if m := coverAt(t, repo, "trust/list.pem"); m == nil || m.Kind != Decoy {
		t.Errorf("under a later .coopignore rule = %+v, want hidden", m)
	}
}

func TestTrackedShareBindsTheAnswerToTheContent(t *testing.T) {
	repo, _ := trackedShareRepo(t, map[string]string{"a.pem": "one\n"})
	file := filepath.Join(repo, "a.pem")
	yes := func(HiddenFile) bool { return true }
	if err := ApproveTrackedFile(t.Context(), repo, "a.pem", composeDigest([]byte("other\n")), yes); !errors.Is(err, ErrHiddenFileChanged) {
		t.Errorf("another digest: %v, want a refusal", err)
	}
	if err := ApproveTrackedFile(t.Context(), repo, "a.pem", "", func(HiddenFile) bool {
		writeRepoFile(t, file, "swapped\n")
		return true
	}); !errors.Is(err, ErrHiddenFileChanged) {
		t.Errorf("changed during the question: %v, want a refusal", err)
	}
	if err := ApproveTrackedFile(t.Context(), repo, "a.pem", "", func(HiddenFile) bool { return false }); err != nil || HasTrackedShare(repo, "a.pem") {
		t.Errorf("declined: %v, approved = %v", err, HasTrackedShare(repo, "a.pem"))
	}
	approveTracked(t, repo, "a.pem")

	// The launch freezes the bytes it checked, and refuses when they change between the two.
	mounts, _, err := launchMounts(&config.Config{}, repo, "/work")
	if err != nil {
		t.Fatal(err)
	}
	ops := defaultCompositionArtifactOps()
	ops.parent = t.TempDir()
	frozen := slices.Clone(mounts)
	if _, err := snapshotPolicyMounts(repo, frozen, ops); err != nil {
		t.Fatal(err)
	}
	entries, err := buildContextSelection(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, file, "private\n") // the same inode, as an editor that writes in place leaves it
	if data, err := os.ReadFile(find(frozen, "/work/a.pem").Source); err != nil || string(data) != "swapped\n" {
		t.Errorf("the box's copy = %q, %v; want the approved content", data, err)
	}
	if _, err := snapshotPolicyMounts(repo, slices.Clone(mounts), ops); err == nil || !strings.Contains(err.Error(), "hidden again") {
		t.Errorf("a change before the copy: %v, want a refused launch", err)
	}
	if _, _, cleanup, err := stageContextEntries(t.Context(), repo, entries); err == nil || !strings.Contains(err.Error(), "hidden again") {
		cleanup()
		t.Errorf("a change before the build read it: %v, want a refused build", err)
	}
}

func TestTrackedHiddenFilesListsWhatAPersonCanDecide(t *testing.T) {
	repo, _ := trackedShareRepo(t, map[string]string{
		"a.pem": "a\n", "b.pem": "b\n", "c.pem": "c\n", "key.pem": "-----BEGIN RSA PRIVATE KEY-----\n",
		"secrets/x.pem": "x\n", "plain.txt": "x\n", ".env": "x\n", "store.P12": "x\n", "id_rsa.pem": "x\n",
	})
	for _, name := range []string{"a.pem", "b.pem", "c.pem"} {
		approveTracked(t, repo, name)
	}
	writeRepoFile(t, filepath.Join(repo, "b.pem"), "changed\n")
	if err := os.Remove(filepath.Join(repo, "c.pem")); err != nil {
		t.Fatal(err)
	}
	files, more, err := TrackedHiddenFiles(t.Context(), repo)
	if err != nil || more != 0 {
		t.Fatal(more, err)
	}
	x := composeDigest([]byte("x\n"))
	want := []HiddenFile{
		{Path: ".env", Digest: x, Size: 2, Secret: true},
		{Path: "a.pem", Digest: composeDigest([]byte("a\n")), Size: 2, Approved: true},
		{Path: "b.pem", Digest: composeDigest([]byte("changed\n")), Size: 8, Changed: true},
		{Path: "c.pem", Digest: composeDigest([]byte("c\n")), Gone: true},
		{Path: "id_rsa.pem", Digest: x, Size: 2, Secret: true},
		{Path: "key.pem", Digest: composeDigest([]byte("-----BEGIN RSA PRIVATE KEY-----\n")), Size: 32, PrivateKey: true, Secret: true},
		{Path: "store.P12", Digest: x, Size: 2, Secret: true},
	}
	if !slices.Equal(files, want) {
		t.Errorf("files = %+v\nwant %+v", files, want)
	}
	if changed := ChangedTrackedFiles(repo); len(changed) != 1 || changed[0].Path != "b.pem" {
		t.Errorf("changed = %+v, want b.pem", changed)
	}
}

// A box.private folder is a volume of the box's own, so nothing of the host's is shown in it.
func TestTrackedShareStaysOutOfPrivateFolders(t *testing.T) {
	const config = ".agent/project.yaml"
	repo, _ := trackedShareRepo(t, map[string]string{"priv/a.pem": "a\n", "private/b.pem": "b\n", config: "box:\n  private: [priv]\n"})
	asked := false
	err := ApproveTrackedFile(t.Context(), repo, "priv/a.pem", "", func(HiddenFile) bool { asked = true; return true })
	if err == nil || asked || !strings.Contains(err.Error(), "box.private") {
		t.Errorf("in a private folder: %v, asked = %v; want a refusal that names box.private", err, asked)
	}
	approveTracked(t, repo, "private/b.pem")
	// The folder becomes private after the approval.
	writeRepoFile(t, filepath.Join(repo, config), "box:\n  private: [private]\n")
	if m := coverAt(t, repo, "private/b.pem"); m == nil || m.Kind != Decoy {
		t.Errorf("approved before its folder was private = %+v, want hidden", m)
	}
	if got := visibleShares(repo, repo, trackedShares(repo)); len(got) != 0 {
		t.Errorf("visible = %v, want none", got)
	}
}

// Whoever can write the index, as a box may, must not add a file to what a person is asked about.
func TestTrackedShareNeedsTheFileInTheLastCommit(t *testing.T) {
	repo, git := trackedShareRepo(t, map[string]string{"a.pem": "a\n"})
	writeRepoFile(t, filepath.Join(repo, "staged.pem"), "x\n")
	git("add", "staged.pem")
	files, _, err := TrackedHiddenFiles(t.Context(), repo)
	if err != nil || len(files) != 1 || files[0].Path != "a.pem" {
		t.Errorf("files = %+v, %v; want a.pem alone", files, err)
	}
	if err := ApproveTrackedFile(t.Context(), repo, "staged.pem", "", func(HiddenFile) bool { return true }); err == nil {
		t.Error("a file that is only staged was approved")
	}
	empty, git := gitrepo.New(t)
	writeRepoFile(t, filepath.Join(empty, "a.pem"), "a\n")
	git("add", "a.pem")
	if files, _, err := TrackedHiddenFiles(t.Context(), empty); err != nil || len(files) != 0 {
		t.Errorf("before the first commit = %+v, %v; want none", files, err)
	}
}

func TestDamagedTrackedShareRecordCanBeReset(t *testing.T) {
	repo, _ := trackedShareRepo(t, map[string]string{"a.pem": "a\n"})
	approveTracked(t, repo, "a.pem")
	anchor, err := serviceApprovalAnchor(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	record, err := trackedShareRecord(anchor)
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, record, "{")
	if files, _, err := TrackedHiddenFiles(t.Context(), repo); err == nil || !strings.Contains(err.Error(), record) {
		t.Errorf("list = %+v, %v; want an error that names %s", files, err, record)
	}
	yes := func(HiddenFile) bool { return true }
	if err := ApproveTrackedFile(t.Context(), repo, "a.pem", "", yes); err == nil || !strings.Contains(err.Error(), record) {
		t.Errorf("approve = %v, want an error that names %s", err, record)
	}
	if err := WithdrawTrackedFile(t.Context(), repo, "a.pem", "", func() bool { return true }); err != nil {
		t.Fatalf("withdraw = %v, want the record reset", err)
	}
	if HasTrackedShare(repo, "a.pem") {
		t.Error("the reset record approves a file")
	}
	approveTracked(t, repo, "a.pem")
}

// Kernel rules deny the host's file by name and stay as they are. Only the approved copy, mounted at
// the path, can be read.
func TestKernelRulesKeepAnApprovedFileHiddenUnderItsCopy(t *testing.T) {
	repo, _ := trackedShareRepo(t, map[string]string{"a.pem": "a\n", "b.pem": "b\n"})
	capture := func() *filesystemSnapshot {
		t.Helper()
		s, err := captureFilesystemSnapshot(repo, ignoredProfile(repo), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	before, err := capture().digest()
	if err != nil {
		t.Fatal(err)
	}
	approveTracked(t, repo, "a.pem")
	// The marker of the first approval is itself a protected file, so compare the rules of the two.
	s := capture()
	if !s.secretPaths()["a.pem"] || !s.secretPaths()["b.pem"] || len(s.policy.Grants) != 0 {
		t.Fatalf("an approval changed the kernel rules (digest before %s): %+v", before, s.policy)
	}
	a := &filesystemAdmission{snapshots: []*filesystemSnapshot{s}}
	bind := []Mount{{Kind: Bind, Source: repo, Target: "/work"}}
	mounts := a.withApprovedFiles(a.withHiddenFileCovers(bind), repo, visibleShares(repo, repo, trackedShares(repo)))
	if len(mounts) != 2 || mounts[1].Kind != Policy || mounts[1].Target != "/work/a.pem" || mounts[1].Sum == "" || !mounts[1].RO {
		t.Fatalf("mounts = %+v, want the checkout and one approved copy", mounts)
	}
	if got := withoutApproved(a.hiddenPaths(repo), mounts, "/work"); !slices.Equal(got, []string{"b.pem"}) {
		t.Errorf("hidden paths named to the agent = %q, want b.pem", got)
	}
	// A box with no checkout bound has nowhere to show it.
	if got := a.withApprovedFiles(nil, repo, map[string]string{"a.pem": "x"}); len(got) != 0 {
		t.Errorf("mounts without a checkout = %+v", got)
	}
	folder := &filesystemSnapshot{root: repo, objects: map[string]filesystemObject{"a.pem": {mode: fs.ModeDir}},
		policy: fsfilter.Policy{Entries: []fsfilter.Entry{{Path: "a.pem", Flags: fsfilter.Secret}}}}
	if got := (&filesystemAdmission{snapshots: []*filesystemSnapshot{folder}}).withApprovedFiles(bind, repo, map[string]string{"a.pem": "x"}); len(got) != 1 {
		t.Errorf("a folder took the file's place and got a cover: %+v", got)
	}
}

// A private checkout holds the approved file, under the source's approvals, and nothing else hidden.
func TestPrivateCheckoutShowsAnApprovedFile(t *testing.T) {
	pinHome(t)
	spec, head := rebaseFixture(t)
	const list = ".env.tracked"
	approveTracked(t, spec.Repo, list)
	g, attempt, err := NewRebaseGateCheckout(&config.Config{ConfigDir: t.TempDir()}, spec, head)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	attempt.gateCheckout = g
	cover := func() *Mount {
		t.Helper()
		m := &mountAdmission{shares: attempt.gateMounts().shares}
		mounts, _, err := m.prepare(&config.Config{AllowCaseExposedSecrets: true}, g.dir, "/work", nil)
		if err != nil {
			t.Fatal(err)
		}
		return withoutSpellings(find(mounts, "/work/"+list))
	}
	if m := cover(); m == nil || m.Kind != Policy {
		t.Fatalf("the approved file in the private checkout = %+v, want its copy", m)
	}
	if _, err := os.Lstat(filepath.Join(g.dir, ".env")); !os.IsNotExist(err) {
		t.Errorf("another hidden file reached the private checkout: %v", err)
	}
	if status := forkspace.GitOut(g.dir, "status", "--porcelain", "--untracked-files=no"); status != "" {
		t.Errorf("the private checkout is not clean: %q", status)
	}
	writeRepoFile(t, filepath.Join(g.dir, list), "planted\n")
	if m := cover(); m == nil || m.Kind != Decoy {
		t.Errorf("other content in the private checkout = %+v, want hidden", m)
	}
	writeRepoFile(t, filepath.Join(g.dir, list), "tracked secret")
	if err := WithdrawTrackedFile(t.Context(), spec.Repo, list, "", func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if m := cover(); m == nil || m.Kind != Decoy {
		t.Errorf("after the approval was withdrawn = %+v, want hidden", m)
	}
}

// A parked editor box and a kept private checkout are replaced when an approval changes, and keep
// their identity in a project that has none.
func TestTrackedShareChangesTheSessionIdentity(t *testing.T) {
	repo, _ := trackedShareRepo(t, map[string]string{"a.pem": "a\n"})
	authority := func() string {
		t.Helper()
		snap, err := captureSourceSnapshot(context.Background(), repo, ignoredProfile(repo))
		if err != nil {
			t.Fatal(err)
		}
		rules, err := sourceRules(snap, nil)
		if err != nil {
			t.Fatal(err)
		}
		return sourceAuthority(snap, rules)
	}
	approveTracked(t, repo, "a.pem")
	sharing, source := SessionSharing(repo, false), authority()
	if sharing == "" || source == "" {
		t.Fatal("no session identity")
	}
	writeRepoFile(t, filepath.Join(repo, "a.pem"), "changed\n")
	if SessionSharing(repo, false) != sharing || authority() != source {
		t.Error("saving the file on the host replaced a session, which has its own copy")
	}
	approveTracked(t, repo, "a.pem")
	if SessionSharing(repo, false) == sharing || authority() == source {
		t.Error("a new approval left the session's identity as it was")
	}
}

// A new fork starts with the parent's approvals and keeps them until it is removed.
func TestForkTakesTheApprovedFilesOfItsParent(t *testing.T) {
	parent, git := trackedShareRepo(t, map[string]string{"a.pem": "a\n"})
	fork := filepath.Join(t.TempDir(), "fork")
	git("clone", "-q", parent, fork)
	approveTracked(t, parent, "a.pem")
	if err := SnapshotForkApprovals(t.Context(), nil, parent, fork); err != nil {
		t.Fatal(err)
	}
	if err := WithdrawTrackedFile(t.Context(), parent, "a.pem", "", func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if m := coverAt(t, fork, "a.pem"); m == nil || m.Kind != Policy {
		t.Errorf("in the fork = %+v, want the approved copy", m)
	}
	if m := coverAt(t, parent, "a.pem"); m == nil || m.Kind != Decoy {
		t.Errorf("in the parent after it withdrew = %+v, want hidden", m)
	}
	anchor, err := serviceApprovalAnchor(fork, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := RetireForkApprovals(t.Context(), parent, fork); err != nil {
		t.Fatal(err)
	}
	if record, err := trackedShareRecord(anchor); err != nil {
		t.Fatal(err)
	} else if _, err := os.Lstat(record); !os.IsNotExist(err) {
		t.Errorf("removing the fork left its approvals: %v", err)
	}
}
