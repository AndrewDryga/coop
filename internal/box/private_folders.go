package box

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// The labels of a box.private volume. The checkout label is what removes a fork's volumes with the
// fork (RemovePrivateVolumes); the folder label says what a volume holds in `docker volume ls`.
const (
	LabelPrivateFolder   = "private-folder" // the LabelKey value of a box.private volume
	LabelPrivateCheckout = "coop.private.checkout"
	LabelPrivateFolderOf = "coop.private.folder"
	privateSetupLabel    = "coop.private.setup"
)

// privateFolderMounts is box.private for spec's box: a volume of the checkout's own over each listed
// folder, writable unless the box's checkout is read-only, so the box never reads or writes the
// host's folder there. A folder the checkout lacks is made on the host first: Docker would make the
// mount point itself, as root on native Linux, and secret protection reads the checkout before then.
// Only a lasting checkout gets them (lastingCheckout).
func privateFolderMounts(spec RunSpec, folders []string, workdir string) ([]Mount, error) {
	generation, lasting, err := lastingCheckout(spec)
	if err != nil || !lasting {
		return nil, err
	}
	workspace := spec.executionWorkspace()
	review, err := ReviewPrivateFolders(workspace, folders)
	if err != nil {
		return nil, err
	}
	if len(review.Shared) > 0 {
		fmt.Fprintln(networkLaunchStderr(spec), "Some folders are still private. Run coop approve to review sharing them with the box.")
		folders = review.effective()
		if err := project.NormalizePrivate(folders); err != nil {
			return nil, fmt.Errorf("run coop approve to review the private folders first: %w", err)
		}
	}
	if g := spec.gateCheckout; g != nil && g.fork != "" && !slices.Equal(g.private, review.effective()) {
		return nil, errors.New("private folder policy changed while preparing the rebase check")
	}
	mounts := make([]Mount, 0, len(folders))
	hidden := NewShadowDecider(spec.Repo)
	for _, folder := range folders {
		if err := preparePrivateFolder(spec.Repo, folder, hidden); err != nil {
			return nil, err
		}
		mounts = append(mounts, Mount{Kind: Private, Source: privateVolume(workspace, folder, generation), Target: workdir + "/" + folder, RO: spec.RepoReadOnly})
	}
	ctx := spec.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return mounts, review.save(ctx, review.effective())
}

// lastingCheckout reports whether spec's box works in a checkout that outlives it: the project's own
// or one of its forks. A merge gate's scratch tree, a sign-in, a controller job or a grading box keeps
// nothing between runs, and a volume named after its folder would outlast it with nothing to remove
// it. A run without the cache volume gets none either: the volumes persist between runs as the
// cache does, which an eval trial must not share.
func lastingCheckout(spec RunSpec) (forkspace.Generation, bool, error) {
	if !spec.Cache || spec.Repo == "" || spec.Login || spec.FormatCorrection || spec.GradeSnapshot || spec.ControllerJob || spec.HandshakeOnly {
		return "", false, nil
	}
	policy := projectPolicyRepo(spec)
	workspace := spec.executionWorkspace()
	parent, identity, err := storageBinding(workspace, canonicalWorkspace(workspace))
	if err != nil {
		return "", false, err
	}
	same := SameFolder(workspace, policy)
	if identity == nil {
		return "", same, nil
	}
	return identity.Generation, same || SameFolder(parent, policy), nil
}

// preparePrivateFolder checks each part of folder's path in repo on the disk, never following a
// link, and makes the parts that are missing. A part hidden from the box is refused under either
// protection, so a setting works the same on every machine: kernel protection denies Docker the
// hidden folder it would mount over, and mount protection's read-only stand-in for a hidden folder
// above it has no room for the mount point.
func preparePrivateFolder(repo, folder string, hidden func(string) (bool, error)) error {
	refuse := func(rel, why string) error {
		return fmt.Errorf("%s: box.private %q: %s %s", project.File, folder, rel, why)
	}
	current, rel := repo, ""
	for _, name := range strings.Split(folder, "/") {
		current, rel = filepath.Join(current, name), filepath.ToSlash(filepath.Join(rel, name))
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			if err = os.Mkdir(current, 0o755); err == nil || errors.Is(err, os.ErrExist) {
				info, err = os.Lstat(current)
			}
		}
		switch {
		case err != nil:
			return fmt.Errorf("%s: box.private %q: %w", project.File, folder, err)
		case info.Mode()&os.ModeSymlink != 0:
			return refuse(rel, "is a link; co:op mounts a private folder only over a real folder")
		case !info.IsDir():
			return refuse(rel, "is a file; co:op mounts a private folder only over a real folder")
		}
		if secret, err := hidden(rel); err != nil {
			return fmt.Errorf("%s: box.private %q: %w", project.File, folder, err)
		} else if secret {
			return refuse(rel, "is hidden from the box by .coopignore or a secret's name, so no volume can be mounted there; "+
				"a private folder already keeps the host's files out of the box, so stop hiding it or list another folder")
		}
	}
	return nil
}

// privateVolume names the volume of folder in checkout: the checkout's folder name and a digest of
// its real path, as the cache volume names its project, then the folder. A folder name Docker cannot
// carry as it is, or a long one, is shortened and gets a digest of its own, so two folders never
// share a name. A box user other than the default gets its own, as the cache volume does.
func privateVolume(checkout, folder string, generation forkspace.Generation) string {
	canon := canonicalWorkspace(checkout)
	scope, size := canon, 4
	if generation != "" {
		// A path can be reused after interrupted cleanup. Only the exact
		// fork that populated these dependencies may reopen them.
		scope, size = canon+"\x00"+string(generation), 16
	}
	sum := sha256.Sum256([]byte(scope))
	name := strings.TrimPrefix(ServicesProject(canon), "coop-")
	if len(name) > 32 {
		name = name[:32]
	}
	return boxAgentIdentity().volume("coop-private-" + name + "-" + hex.EncodeToString(sum[:size]) + "-" + privateVolumeFolder(folder))
}

func privateVolumeFolder(folder string) string {
	slug := []byte(strings.ToLower(folder))
	for i, c := range slug {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-') {
			slug[i] = '-'
		}
	}
	if string(slug) == folder && len(slug) <= 32 {
		return folder
	}
	sum := sha256.Sum256([]byte(folder))
	return string(slug[:min(len(slug), 23)]) + "-" + hex.EncodeToString(sum[:])[:8]
}

// withPrivateFolders puts the private folders' volumes in the box's mount plan. The volume replaces
// all of a folder, so a mount Coop planned at or under one goes: a secret's cover, a .coopignore
// policy or a read-only snapshot would only add an empty mount point inside the volume, and the
// host's files under the folder are out of the box's reach anyway.
func withPrivateFolders(mounts, private []Mount) []Mount {
	if len(private) == 0 {
		return mounts
	}
	kept := make([]Mount, 0, len(mounts)+len(private))
	for _, m := range mounts {
		if !underPrivateFolder(m.Target, private) {
			kept = append(kept, m)
		}
	}
	return append(kept, private...)
}

func underPrivateFolder(target string, private []Mount) bool {
	for _, p := range private {
		if target == p.Target || strings.HasPrefix(target, p.Target+"/") {
			return true
		}
	}
	return false
}

// ensurePrivateVolumes makes each private volume the box mounts that does not exist yet, labelled
// with its checkout and folder, and gives it to the box's user. Docker makes a volume it first mounts
// owned by root when the image lacks the folder, as it always lacks a checkout's, and the box's
// user could not write in it. A coop stopped between the two steps leaves a volume only root can
// write: removing it lets the next box make it again.
func ensurePrivateVolumes(ctx context.Context, rt runtime.Runtime, docker *runtime.Docker, image, checkout, workdir string, mounts []Mount) error {
	var names []string
	folders := map[string]string{}
	for _, m := range mounts {
		if m.Kind == Private {
			names = append(names, m.Source)
			folders[m.Source] = strings.TrimPrefix(m.Target, workdir+"/")
		}
	}
	if len(names) == 0 {
		return nil
	}
	// A volume exists before chown finishes. A concurrent first launch
	// must wait until all of this checkout's volumes are ready.
	canon := canonicalWorkspace(checkout)
	record, err := privateFolderRecord(canon)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(record), 0700); err != nil {
		return err
	}
	lock, err := lockHiddenFiles(ctx, canon, record+".setup.lock")
	if err != nil {
		return fmt.Errorf("prepare box.private volumes: %w", err)
	}
	defer lock.Close()
	if docker == nil && rt.SilentContext(ctx, append([]string{"volume", "inspect"}, names...)...) {
		return nil
	}
	var missing []string
	for _, name := range names {
		if docker != nil {
			ref := runtime.DockerRef{Name: name, Labels: map[string]string{LabelKey: LabelPrivateFolder}}
			volume, present, err := docker.InspectVolume(ctx, ref)
			if err != nil {
				return fmt.Errorf("inspect box.private volume %s: %w", name, err)
			}
			if present {
				if volume.Labels[LabelPrivateCheckout] != canon || volume.Labels[LabelPrivateFolderOf] != folders[name] {
					return fmt.Errorf("box.private volume %s belongs to a different checkout or folder", name)
				}
				continue
			}
		} else if rt.SilentContext(ctx, "volume", "inspect", name) {
			continue
		}
		missing = append(missing, name)
	}
	if len(missing) == 0 {
		return nil
	}
	run := func(args ...string) error {
		var stderr bytes.Buffer
		start := rt.RunContext
		if docker != nil {
			start = docker.RunWorkloadInterruptible
		}
		code, err := start(ctx, nil, io.Discard, &stderr, args...)
		if err == nil && code != 0 {
			err = fmt.Errorf("%s exited with status %d: %s", args[0], code, strings.TrimSpace(stderr.String()))
		}
		return err
	}
	chown := []string{"run", "--rm", "--network", "none", "--user", "root"}
	if docker != nil {
		chown = append(chown, "--pull=never", "--no-healthcheck")
	}
	if rt.SupportsRunLimits() {
		chown = append(chown, "--cap-drop", "ALL", "--cap-add", "CHOWN", "--security-opt", "no-new-privileges")
	}
	// Docker may return an existing volume from create. An uncertain
	// inspection must never turn into a chown or removal by name alone.
	owns := func(ctx context.Context, ref runtime.DockerRef) bool {
		rows, err := rt.VolumeLabels(ctx, privateSetupLabel, ref.Labels[privateSetupLabel])
		return err == nil && len(rows) == 1 && rows[0].Name == ref.Name
	}
	var created []runtime.DockerRef
	var targets []string
	// Fresh, empty volumes the box's user could not write in: the next launch makes them again.
	removeCreated := func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, ref := range created {
			if docker != nil {
				_ = docker.RemoveVolume(cleanup, ref)
			} else if owns(cleanup, ref) {
				_ = rt.RemoveVolume(cleanup, ref.Name)
			}
		}
	}
	for i, name := range missing {
		if err := ctx.Err(); err != nil {
			removeCreated()
			return err
		}
		ref := runtime.DockerRef{Name: name, Labels: map[string]string{LabelKey: LabelPrivateFolder, privateSetupLabel: rand.Text()}}
		if docker != nil {
			_, err = docker.CreateVolumeWithLabels(ctx, ref, map[string]string{
				LabelPrivateCheckout: canon, LabelPrivateFolderOf: folders[name],
			})
		} else {
			err = run("volume", "create", "--label", LabelKey+"="+LabelPrivateFolder,
				"--label", LabelPrivateCheckout+"="+canon, "--label", LabelPrivateFolderOf+"="+folders[name],
				"--label", privateSetupLabel+"="+ref.Labels[privateSetupLabel], name)
			if err == nil && !owns(ctx, ref) {
				err = errors.New("could not verify a fresh volume")
			}
		}
		if !errors.Is(err, runtime.ErrDockerCreateNotAttempted) {
			created = append(created, ref)
		}
		if err != nil {
			removeCreated()
			return fmt.Errorf("create the box.private volume %s: %w", name, err)
		}
		target := fmt.Sprintf("/coop-private/%d", i)
		chown, targets = append(chown, "-v", name+":"+target), append(targets, target)
	}
	chown = append(append(chown, "--entrypoint", "chown", image, boxAgentIdentity().user()), targets...)
	if err := run(chown...); err != nil {
		removeCreated()
		return fmt.Errorf("give the box.private volumes to the box's user: %w", err)
	}
	return nil
}

// RemovePrivateVolumes removes the box.private volumes of checkout, found by the checkout label Coop
// gave them, and reports how many. A box that still mounts one keeps it, and that refusal is
// returned.
func RemovePrivateVolumes(ctx context.Context, rt runtime.Runtime, checkout string) (int, error) {
	if rt.IsApple() {
		// Fork teardown holds the lifecycle lock. Check the engine too in
		// case a killed launcher left its VM using the private folders.
		// Apple may still list a --rm VM briefly after the CLI exits.
		// Require a fresh empty inventory, even for a stopped VM.
		label := applePrivateName(checkout)
		deadline := time.Now().Add(2 * time.Second)
		for {
			users, err := rt.ContainerLabels(ctx, LabelPrivateCheckout, label)
			if err != nil {
				return 0, err
			}
			if len(users) == 0 {
				break
			}
			if time.Now().After(deadline) {
				return 0, errors.New("a box still uses this checkout's private folders")
			}
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return removeApplePrivateFolders(config.LocalRoot(), checkout)
	}
	return rt.RemoveVolumesByLabel(ctx, LabelPrivateCheckout, canonicalWorkspace(checkout))
}
