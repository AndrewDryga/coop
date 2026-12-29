package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/secretname"
	"github.com/AndrewDryga/coop/internal/shadowpath"
)

// A built-in name such as *.pem hides a file whatever it holds, so a public certificate that Git
// tracks is hidden too. A person can approve one such file by its exact content. The box then gets a
// read-only copy of those bytes at the file's own path, and the image build may copy the file.
//
// The approval names one path and one digest, in host state no box can reach. Other content at the
// path is hidden until a person approves it, and nothing the box does can extend an approval. The
// host's own file stays under the rules of every hidden file, so NewShadowDecider still calls it
// hidden: reviews, merges and the secret scan treat it as before.

const (
	// maxTrackedShareBytes is the size a launch copies for one mount (snapshotPolicyMounts).
	maxTrackedShareBytes = coopIgnoreSnapshotLimit
	maxTrackedShares     = 256
	// maxHiddenFileRows bounds the files a review reads and lists.
	maxHiddenFileRows = 200
)

type approvedFile struct {
	Path   string `json:"path"`
	Sha256 string `json:"sha256"`
}

// HiddenFile is one tracked file that only its name hides, or a standing approval of one.
type HiddenFile struct {
	Path   string
	Digest string // SHA-256 of the present content; of the approved content when Gone
	Size   int64
	// Approved says boxes see this content. Changed says other content was approved, so the file is
	// hidden again. Gone says an approval stands and no file it could show is there.
	Approved, Changed, Gone bool
	PrivateKey              bool // the content has a PEM private key in it
	Secret                  bool // it has one, or its name is another secret's than *.pem
}

func trackedShareRecord(anchor string) (string, error) {
	root, err := serviceStateRoot("tracked-file-approvals")
	if err != nil {
		return "", err
	}
	return filepath.Join(root, anchor+".json"), nil
}

// ErrTrackedSharesDamaged says the host record of the approvals cannot be understood. It approves
// nothing, so a reset or withdrawing any file loses no approval that still worked.
var ErrTrackedSharesDamaged = errors.New("the record of approved hidden files is damaged")

func readTrackedShares(anchor string) ([]approvedFile, error) {
	file, err := trackedShareRecord(anchor)
	if err != nil {
		return nil, err
	}
	dir, err := safefile.OpenRoot(filepath.Dir(file))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	data, err := safefile.ReadRegular(dir, filepath.Base(file), 8<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []approvedFile
	bad := json.Unmarshal(data, &files) != nil || len(files) > maxTrackedShares
	for i, f := range files {
		bad = bad || !validTrackedShare(f.Path) || len(f.Sha256) != 64 || i > 0 && files[i-1].Path >= f.Path
	}
	if bad {
		return nil, fmt.Errorf("%w: %s. coop approve --reset-hidden-files starts a new one", ErrTrackedSharesDamaged, file)
	}
	return files, nil
}

func writeTrackedShares(file string, files []approvedFile) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(append([]approvedFile{}, files...))
	if err != nil {
		return err
	}
	return config.WriteFileAtomicMode(file, append(data, '\n'), 0o600)
}

// validTrackedShare also refuses a colon, which a container mount cannot name.
func validTrackedShare(name string) bool {
	return validSharePath(name) && !strings.Contains(name, ":")
}

// trackedShares is every standing approval of the checkout. One that cannot be read approves nothing.
func trackedShares(repo string) []approvedFile {
	files, _ := checkoutTrackedShares(repo)
	return files
}

func checkoutTrackedShares(repo string) ([]approvedFile, error) {
	anchor, err := serviceApprovalAnchor(repo, false)
	if err != nil {
		return nil, nil // a checkout without approvals has no identity
	}
	return readTrackedShares(anchor)
}

// TrackedSharesDamaged reports a record of approvals that only a reset or a withdrawal can replace.
func TrackedSharesDamaged(repo string) bool {
	_, err := checkoutTrackedShares(repo)
	return errors.Is(err, ErrTrackedSharesDamaged)
}

// approvalPrivateFolders is the box.private folders of the checkout's boxes. The box has a volume of
// its own there, so the host's files in them are never shown.
func approvalPrivateFolders(repo string) ([]string, error) {
	p, err := project.Load(repo)
	if err != nil {
		return nil, err
	}
	review, err := ReviewPrivateFolders(repo, p.Box.Private)
	if err != nil {
		return nil, err
	}
	return review.effective(), nil
}

// secretFile reports a file that is more than a certificate by name: data has a private key, or a
// secret name other than *.pem matches.
func secretFile(name string, data []byte) (privateKey, secret bool) {
	privateKey = bytes.Contains(data, []byte("PRIVATE KEY-----"))
	base := strings.ToLower(path.Base(name))
	return privateKey, privateKey || slices.ContainsFunc(secretname.SecretGlobs, func(glob string) bool {
		ok, _ := path.Match(glob, base)
		return ok && glob != "*.pem"
	})
}

// committedFiles lists the paths of the last commit, or name alone. A box can write the index, so a
// person is asked only about files a commit has too.
func committedFiles(ctx context.Context, repo string, name ...string) (map[string]bool, error) {
	args := append([]string{"ls-tree", "-r", "-z", "--name-only", "--full-tree", "HEAD", "--"}, name...)
	out, err := forkspace.ObserveGit(ctx, repo, args...)
	if err != nil {
		if _, _, unborn := forkspace.UnbornBranch(ctx, repo); unborn == nil {
			return nil, nil
		}
		return nil, err
	}
	files := map[string]bool{}
	for file := range strings.SplitSeq(string(out), "\x00") {
		files[file] = true
	}
	return files, nil
}

// readTrackedShare reads the file at name in the pinned root when an approval could show it.
func readTrackedShare(root *os.File, name string) ([]byte, error) {
	return safefile.ReadRegular(root, name, maxTrackedShareBytes)
}

func readTrackedShareAt(dir, name string) ([]byte, error) {
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return readTrackedShare(root, name)
}

// visibleShares is the part of approved whose exact content is at its path in root, where only the
// file's own name hides it by the rules of rules. A private checkout is judged by the rules of the
// project it was copied from: the folders above the copy have none of them.
func visibleShares(root, rules string, approved []approvedFile) map[string]string {
	if len(approved) == 0 {
		return nil
	}
	private, err := approvalPrivateFolders(rules)
	if err != nil {
		return nil
	}
	dir, err := safefile.OpenRoot(root)
	if err != nil {
		return nil
	}
	defer dir.Close()
	visible := map[string]string{}
	for _, f := range approved {
		if only, err := shadowpath.OnlyNameHides(rules, f.Path); err != nil || !only || covers(private, f.Path) {
			continue
		}
		if data, err := readTrackedShare(dir, f.Path); err == nil && composeDigest(data) == f.Sha256 {
			visible[f.Path] = f.Sha256
		}
	}
	return visible
}

// approvedFor is the approvals that govern root: a private checkout has those of its source.
func (s *checkShares) approvedFor(root string) (rules string, approved []approvedFile) {
	if s != nil && s.dir == root && s.source != "" {
		root = s.source
	}
	return root, trackedShares(root)
}

// approvedCover shows one approved file at target: a read-only copy of exactly the bytes sum names,
// which snapshotPolicyMounts makes and checks.
func approvedCover(root, target, name, sum string) Mount {
	return Mount{Kind: Policy, Source: filepath.Join(root, filepath.FromSlash(name)), Target: path.Join(target, name), RO: true, Sum: sum}
}

// showApproved puts the approved copy where the plan has an empty cover for the file. A file the plan
// does not cover under exactly that name keeps what it has.
func showApproved(mounts []Mount, root, target string, visible map[string]string) {
	for i, m := range mounts {
		if m.Kind != Decoy {
			continue
		}
		if name, inside := strings.CutPrefix(m.Target, target+"/"); inside && visible[name] != "" {
			mounts[i] = approvedCover(root, target, name, visible[name])
		}
	}
}

// withApprovedFiles mounts the approved copies over the files of repo. The kernel rules are the same
// with and without them: they deny the host's own file by name, and the copy, which lies outside the
// checkout, is all the box can read. Host edits reach neither the copy nor the box.
func (a *filesystemAdmission) withApprovedFiles(mounts []Mount, repo string, visible map[string]string) []Mount {
	at := slices.IndexFunc(mounts, func(m Mount) bool { return m.Kind == Bind && m.Source == repo })
	if len(visible) == 0 || at < 0 {
		return mounts
	}
	target := mounts[at].Target
	showApproved(mounts, repo, target, visible)
	for _, snapshot := range a.snapshots {
		if snapshot.root != repo {
			continue
		}
		for _, entry := range snapshot.policy.Entries {
			sum := visible[entry.Path]
			object, known := snapshot.objects[entry.Path]
			if sum == "" || !known || !object.mode.IsRegular() || entry.Flags&fsfilter.Secret == 0 {
				continue
			}
			cover := approvedCover(repo, target, entry.Path, sum)
			if !slices.ContainsFunc(mounts, func(m Mount) bool { return m.Target == cover.Target }) {
				mounts = append(mounts, cover)
			}
		}
	}
	return mounts
}

// withoutApproved drops the paths under target the plan shows an approved copy of.
func withoutApproved(hidden []string, mounts []Mount, target string) []string {
	shown := map[string]bool{}
	for _, m := range mounts {
		if m.Sum != "" {
			shown[strings.TrimPrefix(m.Target, target+"/")] = true
		}
	}
	return slices.DeleteFunc(hidden, func(name string) bool { return shown[name] })
}

// TrackedHiddenFiles lists the tracked files a person can approve and every standing approval,
// sorted by path. more is how many files past the list's bound were left out; approvals never are.
func TrackedHiddenFiles(ctx context.Context, repo string) (files []HiddenFile, more int, err error) {
	standing, err := checkoutTrackedShares(repo)
	if err != nil {
		return nil, 0, err
	}
	approved := map[string]string{}
	for _, f := range standing {
		approved[f.Path] = f.Sha256
	}
	if _, err := os.Lstat(filepath.Join(repo, ".git")); errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	out, err := forkspace.GitOutput(repo, "ls-files", "-z")
	if err != nil {
		return nil, 0, err
	}
	committed, err := committedFiles(ctx, repo)
	if err != nil {
		return nil, 0, err
	}
	seen := map[string]bool{}
	add := func(name string) {
		seen[name] = true
		file, err := trackedHiddenFile(repo, name)
		sum, standing := approved[name]
		switch {
		case err != nil && !standing:
			return // a hidden folder or a .coopignore rule hides it too, or it is no regular file
		case err != nil:
			files = append(files, HiddenFile{Path: name, Digest: sum, Gone: true})
			return
		}
		file.Approved, file.Changed = standing && sum == file.Digest, standing && sum != file.Digest
		files = append(files, file)
	}
	for name := range approved {
		add(name)
	}
	candidates := 0
	for name := range strings.SplitSeq(out, "\x00") {
		if !committed[name] || seen[name] || !shadowpath.BuiltinHidden(path.Base(name)) || !validTrackedShare(name) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if candidates++; candidates > maxHiddenFileRows {
			more++
			continue
		}
		add(name)
	}
	slices.SortFunc(files, func(a, b HiddenFile) int { return strings.Compare(a.Path, b.Path) })
	return files, more, nil
}

// ApprovedTrackedFiles is the path of every standing approval.
func ApprovedTrackedFiles(repo string) []string {
	var names []string
	for _, f := range trackedShares(repo) {
		names = append(names, f.Path)
	}
	return names
}

// ChangedTrackedFiles is the approved files whose content is no longer what a person approved.
func ChangedTrackedFiles(repo string) []HiddenFile {
	var changed []HiddenFile
	for _, f := range trackedShares(repo) {
		if file, err := trackedHiddenFile(repo, f.Path); err == nil && file.Digest != f.Sha256 {
			file.Changed = true
			changed = append(changed, file)
		}
	}
	return changed
}

// trackedHiddenFile reads the file at name, or says why no approval can show it. It does not ask Git.
func trackedHiddenFile(repo, name string) (HiddenFile, error) {
	if !validTrackedShare(name) {
		return HiddenFile{}, errors.New("choose one tracked file relative to this checkout, outside Git, Claude, Codex and .coopignore")
	}
	only, err := shadowpath.OnlyNameHides(repo, name)
	if err != nil {
		return HiddenFile{}, err
	}
	if !only {
		return HiddenFile{}, errors.New("a hidden folder or a .coopignore rule also hides this file, so it cannot be approved")
	}
	private, err := approvalPrivateFolders(repo)
	if err != nil {
		return HiddenFile{}, err
	}
	if covers(private, name) {
		return HiddenFile{}, errors.New("a box.private folder holds this file, so boxes never see this computer's copy and it cannot be approved")
	}
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return HiddenFile{}, err
	}
	defer root.Close()
	data, err := readTrackedShare(root, name)
	if err != nil {
		return HiddenFile{}, fmt.Errorf("choose an existing regular file of at most 1 MiB: %w", err)
	}
	file := HiddenFile{Path: name, Digest: composeDigest(data), Size: int64(len(data))}
	file.PrivateKey, file.Secret = secretFile(name, data)
	return file, nil
}

// IsTrackedHiddenFile reports whether a built-in name hides name and Git tracks it, so an approval
// of it is one of exact content. Another hidden file takes the exception for Git-ignored ones.
func IsTrackedHiddenFile(repo, name string) (bool, error) {
	if !validSharePath(name) || !secretname.Hidden(path.Base(name)) {
		return false, nil
	}
	if _, err := os.Lstat(filepath.Join(repo, ".git")); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	out, err := forkspace.GitOutput(repo, "ls-files", "-z", "--", ":(top,literal)"+name)
	if err != nil {
		return false, err
	}
	// An exact name: a folder's own name lists the files in it.
	return slices.Contains(strings.Split(out, "\x00"), name), nil
}

// HasTrackedShare reports a standing approval of name, whatever is there now.
func HasTrackedShare(repo, name string) bool {
	return slices.ContainsFunc(trackedShares(repo), func(f approvedFile) bool { return f.Path == name })
}

// ErrHiddenFileChanged says the file is not the one the person was shown.
var ErrHiddenFileChanged = errors.New("the file changed after it was reviewed, so nothing was saved")

// ApproveTrackedFile saves the approval of the content confirm is shown. A digest, when given, must
// be the content's own: a program passes the one its person reviewed.
func ApproveTrackedFile(ctx context.Context, repo, name, digest string, confirm func(HiddenFile) bool) error {
	tracked, err := IsTrackedHiddenFile(repo, name)
	if err != nil {
		return err
	}
	if !tracked {
		return errors.New("choose a file that Git tracks and a built-in secret name hides")
	}
	committed, err := committedFiles(ctx, repo, name)
	if err != nil {
		return err
	}
	if !committed[name] {
		return errors.New("this file is not in the last commit, so it cannot be approved")
	}
	shown, err := trackedHiddenFile(repo, name)
	if err != nil {
		return err
	}
	if digest != "" && digest != shown.Digest {
		return ErrHiddenFileChanged
	}
	return changeFileApproval(ctx, repo, true, func() bool { return confirm(shown) }, trackedShareRecord, func(anchor, file string) error {
		now, err := trackedHiddenFile(repo, name)
		if err != nil {
			return err
		}
		if now.Digest != shown.Digest {
			return ErrHiddenFileChanged
		}
		files, err := readTrackedShares(anchor)
		if err != nil {
			return err
		}
		i, found := slices.BinarySearchFunc(files, name, func(f approvedFile, name string) int { return strings.Compare(f.Path, name) })
		if found {
			files[i].Sha256 = shown.Digest
		} else {
			if len(files) >= maxTrackedShares {
				return fmt.Errorf("this checkout already shows %d approved hidden files", len(files))
			}
			files = slices.Insert(files, i, approvedFile{Path: name, Sha256: shown.Digest})
		}
		return writeTrackedShares(file, files)
	})
}

// WithdrawTrackedFile removes the approval of name, whatever its content is now. A digest, when
// given, must be the approved content's or the present one's: what a review showed for the file. A
// damaged record is replaced by an empty one.
func WithdrawTrackedFile(ctx context.Context, repo, name, digest string, confirm func() bool) error {
	if digest != "" && !slices.Contains(trackedShares(repo), approvedFile{Path: name, Sha256: digest}) {
		if now, err := trackedHiddenFile(repo, name); err != nil || now.Digest != digest {
			return ErrHiddenFileChanged
		}
	}
	return changeFileApproval(ctx, repo, false, confirm, trackedShareRecord, func(anchor, file string) error {
		files, err := readTrackedShares(anchor)
		if err != nil && !errors.Is(err, ErrTrackedSharesDamaged) {
			return err
		}
		return writeTrackedShares(file, slices.DeleteFunc(files, func(f approvedFile) bool { return f.Path == name }))
	})
}

// ResetTrackedShares replaces a damaged record of approvals with an empty one. It refuses any other
// record, so it never removes an approval coop can read.
func ResetTrackedShares(ctx context.Context, repo string, confirm func() bool) error {
	notDamaged := errors.New("the record of approved hidden files is not damaged, so nothing changed")
	if !TrackedSharesDamaged(repo) {
		return notDamaged
	}
	return changeFileApproval(ctx, repo, false, confirm, trackedShareRecord, func(anchor, file string) error {
		if _, err := readTrackedShares(anchor); !errors.Is(err, ErrTrackedSharesDamaged) {
			return notDamaged
		}
		return writeTrackedShares(file, nil)
	})
}
