package box

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// The private store binds the current definition to the exact local manifest.
// Keep the stock build and its successful network smoke separate: a build
// alone proves nothing about the proxy or the running API.
const appleQualification = "apple-v1:"

func appleBase() string {
	cfg := &config.Config{BaseImage: ManagedBaseRepository}
	ResolveBaseImage(cfg)
	return cfg.BaseImage
}

func imageStore(cfg *config.Config, repo string) (*networkstate.Store, error) {
	root, err := NetworkStatePath()
	if err != nil {
		return nil, err
	}
	exposed := ConfigExposureRoots(cfg)
	if repo != "" {
		exposed = append(exposed, repo)
	}
	return networkstate.Open(root, exposed)
}

func recordAppleBase(ctx context.Context, rt runtime.Runtime, cfg *config.Config) error {
	if !rt.AppleReady() || cfg.BaseImage != appleBase() {
		return nil
	}
	store, err := imageStore(cfg, "")
	if err != nil {
		return err
	}
	defer store.Close()
	return store.ApproveProjectBuild("apple-stock-"+appleBase(), baseDefHash(), rt.ImageIDContext(ctx, appleBase()))
}

func appleStockID(ctx context.Context, rt runtime.Runtime, store *networkstate.Store) string {
	id := store.ApprovedProjectBuild("apple-stock-"+appleBase(), baseDefHash())
	if id == "" || rt.ImageIDContext(ctx, appleBase()) != id {
		return ""
	}
	return id
}

func appleQualified(store *networkstate.Store, ref string) bool {
	id, ok := strings.CutPrefix(ref, appleQualification)
	return ok && id != "" && store.ApprovedProjectBuild("apple-smoke-"+appleBase(), baseDefHash()) == id
}

func qualifyApple(ctx context.Context, rt runtime.Runtime, store *networkstate.Store, setup func(context.Context) error) (string, error) {
	current := func() string {
		id := appleStockID(ctx, rt, store)
		if id != "" && appleQualified(store, appleQualification+id) {
			return appleQualification + id
		}
		return ""
	}
	if ref := current(); ref != "" {
		return ref, nil
	}
	if setup != nil {
		if err := setup(ctx); err != nil {
			return "", err
		}
		if ref := current(); ref != "" {
			return ref, nil
		}
	}
	return "", errors.New("run 'coop net setup' to verify Apple Container and the current co:op image")
}

func appleInputs(ctx context.Context, repo, baseID string) (string, error) {
	project, err := canonicalProjectDir(repo)
	if err != nil {
		return "", err
	}
	entries, err := buildContextSelection(ctx, project)
	if err != nil {
		return "", err
	}
	tree, err := contextDigest(ctx, project, entries, nil)
	if err != nil {
		return "", err
	}
	return appleBuildInputs(project, baseID, filteredProjectDockerfile(project), tree), nil
}

func appleBuildInputs(project, baseID, dfRel, tree string) string {
	return projectBuildDigest([]string{"apple-project-v2", project, baseID, dfRel, projectBuildSettings(), tree})
}

// The same private approval is re-read on every launch, including ACP
// children. A mutable project tag, or another checkout with the same name,
// cannot adopt a reviewed build.
func appleProjectID(ctx context.Context, rt runtime.Runtime, store *networkstate.Store, repo, baseID string) (string, string, error) {
	tag := ImageForRepo(repo, appleBase(), "")
	inputs, err := appleInputs(ctx, repo, baseID)
	if err != nil {
		return "", "", err
	}
	id, reason := store.ProjectBuildStatus("apple-"+tag, inputs)
	if id == "" || rt.ImageIDContext(ctx, tag) != id {
		if reason == "" {
			reason = "the reviewed image was removed or replaced"
		}
		return "", "", &ProjectBuildRequired{Dockerfile: filteredProjectDockerfile(repo), Reason: reason}
	}
	return tag, id, nil
}

// BuildAppleProject is called only by an explicit filtered build. No agent
// launch can approve a Dockerfile or refresh its source snapshot.
func BuildAppleProject(ctx context.Context, rt runtime.Runtime, cfg *config.Config, repo string, plan BuildPlan, version string, out io.Writer) (ImageChange, error) {
	if cfg.BaseImage != appleBase() {
		return ImageChange{}, errors.New("filtered Apple builds require co:op's managed base image")
	}
	if !plan.Project || plan.Toolchain {
		if err := BuildManagedBase(ctx, rt, cfg, version, out); err != nil {
			return ImageChange{}, err
		}
		return ImageChange{}, nil
	}
	if !plan.CarriesQualifiedClients() {
		return ImageChange{}, errors.New("derive the project image from COOP_BASE_IMAGE to retain co:op's locked clients")
	}
	b, err := PrepareFilteredProjectBuild(ctx, cfg, RunSpec{Repo: repo})
	if err != nil {
		return ImageChange{}, err
	}
	defer b.Close()
	return b.buildApple(ctx, rt, cfg, version, out)
}

func (b *PreparedProjectBuild) buildApple(ctx context.Context, rt runtime.Runtime, cfg *config.Config, version string, out io.Writer) (ImageChange, error) {
	if cfg.BaseImage != appleBase() || cfg.ImageOverride != "" || b.settings != projectBuildSettings() {
		return ImageChange{}, errors.New("use the managed base and the reviewed project build settings")
	}
	if err := b.verifySnapshot(ctx); err != nil {
		return ImageChange{}, err
	}
	repo := b.repo
	tag := ImageForRepo(repo, appleBase(), "")
	if filteredProjectDockerfile(repo) != b.dockerfile {
		return ImageChange{}, errors.New("the reviewed Dockerfile changed")
	}
	store, err := imageStore(cfg, repo)
	if err != nil {
		return ImageChange{}, err
	}
	defer store.Close()
	baseID := appleStockID(ctx, rt, store)
	if baseID == "" {
		if err := BuildManagedBase(ctx, rt, cfg, version, out); err != nil {
			return ImageChange{}, err
		}
		baseID = appleStockID(ctx, rt, store)
	}
	if baseID == "" {
		return ImageChange{}, errors.New("cannot verify the managed Apple base")
	}
	project, err := canonicalProjectDir(repo)
	if err != nil {
		return ImageChange{}, err
	}
	before := appleBuildInputs(project, baseID, b.dockerfile, b.digest)
	if b.starting != nil {
		b.starting()
	}
	change := ImageChange{Before: rt.ImageIDContext(ctx, tag)}
	pending := "coop-apple-build:" + newAppleLaunchID()
	defer func() {
		clean, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = rt.RemoveImage(clean, pending)
	}()
	dockerfile, err := b.appleDockerfile()
	if err != nil {
		return ImageChange{}, err
	}
	if err := runBuild(ctx, rt, nil, out, out, projectBuildArgs(b.dir, dockerfile, pending, appleBase(), true, false)...); err != nil {
		return ImageChange{}, err
	}
	change.After = rt.ImageIDContext(ctx, pending)
	if err := proveAppleLayers(ctx, rt, pending, baseID, change.After); err != nil {
		return ImageChange{}, err
	}
	shown, err := b.reviewFiles(ctx)
	if err != nil {
		return ImageChange{}, err
	}
	after, err := appleInputs(ctx, repo, baseID)
	if err != nil || before != after {
		return ImageChange{}, errors.New("project inputs changed during build")
	}
	if code, err := rt.RunContext(ctx, nil, nil, out, "image", "tag", pending, tag); err != nil || code != 0 || rt.ImageIDContext(ctx, tag) != change.After {
		return ImageChange{}, errors.Join(errors.New("could not publish the verified Apple project image"), err)
	}
	StampImageInputs(cfg, repo, tag)
	err = store.ApproveBuildOf(networkstate.BuildOwner{Project: project}, "apple-"+tag, before, change.After)
	if err == nil {
		_ = store.RememberBuildText(project, true, networkstate.BuildComparison{Approval: before, Dockerfile: b.dockerfile, Files: shown})
	}
	return change, err
}

// Apple resolves run arguments by tag only. Pin the selected image under
// an unpredictable launch-local alias and verify that alias before use.
func pinAppleImage(ctx context.Context, rt runtime.Runtime, spec *RunSpec, launch string) (func() error, error) {
	c := spec.CapturedEgress
	baseID := appleStockID(ctx, rt, c.Store)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if baseID == "" || c.QualificationID != appleQualification+baseID || !c.appleSmoke && !appleQualified(c.Store, c.QualificationID) {
		return nil, errors.New("the Apple Container image or setup changed. Run 'coop net setup' again")
	}
	tag, id := appleBase(), baseID
	if !spec.HandshakeOnly && projectDockerfileForRun(*spec) != "" {
		var err error
		tag, id, err = appleProjectID(ctx, rt, c.Store, projectPolicyRepo(*spec), baseID)
		if err != nil {
			return nil, err
		}
	}
	if spec.ExpectedImageID != "" && id != spec.ExpectedImageID {
		return nil, errors.New("the approved image changed after preflight")
	}
	alias := "coop-apple-run:" + launch
	remove, err := pinAppleTag(ctx, rt, tag, alias, id)
	if err != nil {
		return nil, err
	}
	spec.Image = alias
	spec.ExpectedImageID = id
	return remove, nil
}

func pinAppleTag(ctx context.Context, rt runtime.Runtime, tag, alias, id string) (func() error, error) {
	// Removing a tag can queue behind an image export. A CLI timeout
	// does not tell us whether the daemon completed the mutation.
	retry := false
	remove := func() error {
		clean, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		var err error
		if retry && rt.ImageIDContext(clean, alias) != id {
			err = errors.New("cannot verify the temporary Apple image before retrying removal")
		} else {
			err = rt.RemoveImage(clean, alias)
			if err == nil {
				return nil
			}
		}
		retry = true
		check, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		tags, listErr := rt.LocalImageTags(check)
		if listErr == nil && !slices.Contains(tags, alias) {
			return nil
		}
		return errors.Join(err, listErr)
	}
	// A warm editor box can be cancelled during the tag operation. Finish
	// that one mutation so we know whether there is an alias to remove.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tagCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if code, err := rt.RunInterruptible(tagCtx, nil, nil, nil, "image", "tag", tag, alias); err != nil || code != 0 {
		return nil, errors.Join(errors.New("could not pin the Apple Container image"), err)
	}
	actual := rt.ImageIDContext(ctx, alias)
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, remove())
	}
	if actual != id {
		return nil, errors.Join(errors.New("the Apple Container image changed at launch"), remove())
	}
	return remove, nil
}

// Inspect the image's actual root filesystem, never a process running in
// the image. Apple can save a local image as an OCI archive before boot.
type appleManifest struct {
	ID       string
	Variants []struct {
		Digest string
		Config struct {
			RootFS struct {
				DiffIDs []string `json:"diff_ids"`
			}
			Config struct {
				User       string
				Entrypoint []string
			}
		}
	}
}

func appleInspect(ctx context.Context, rt runtime.Runtime, tag, id string) (appleManifest, error) {
	var rows []appleManifest
	var b strings.Builder
	code, err := rt.RunContext(ctx, nil, &b, nil, "image", "inspect", tag)
	if err != nil || code != 0 || json.Unmarshal([]byte(b.String()), &rows) != nil || len(rows) != 1 ||
		len(rows[0].Variants) != 1 || id == "" || "sha256:"+rows[0].ID != id {
		return appleManifest{}, errors.New("cannot prove Apple Container image identity")
	}
	return rows[0], nil
}

func proveAppleLayers(ctx context.Context, rt runtime.Runtime, tag, baseID, id string) error {
	stock, err := appleInspect(ctx, rt, appleBase(), baseID)
	if err != nil {
		return err
	}
	image, err := appleInspect(ctx, rt, tag, id)
	if err != nil {
		return err
	}
	a, b := stock.Variants[0].Config, image.Variants[0].Config
	n := len(a.RootFS.DiffIDs)
	if n == 0 || len(b.RootFS.DiffIDs) < n || !slices.Equal(a.RootFS.DiffIDs, b.RootFS.DiffIDs[:n]) ||
		a.Config.User != b.Config.User || !slices.Equal(a.Config.Entrypoint, b.Config.Entrypoint) {
		return errors.New("the Apple project image must extend co:op's base and retain its non-root user and entrypoint")
	}
	if len(b.RootFS.DiffIDs) == n {
		return nil
	}
	dir, err := os.MkdirTemp("", "coop-image-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "image.tar")
	if code, err := rt.RunContext(ctx, nil, nil, nil, "image", "save", "--platform", "linux/arm64", "-o", file, tag); err != nil || code != 0 {
		return errors.Join(errors.New("cannot inspect the project's OCI layers"), err)
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	return checkAppleArchive(ctx, f, image.Variants[0].Digest, b.RootFS.DiffIDs, n)
}

// Hash only the added layers. Reject an overlay of any client, including
// directory replacements and OCI whiteouts. Never extract untrusted files.
func checkAppleArchive(ctx context.Context, f *os.File, manifest string, diffs []string, base int) error {
	blobs := map[string]*io.SectionReader{}
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if h.Typeflag != tar.TypeReg || path.Dir(h.Name) != "blobs/sha256" {
			continue
		}
		offset, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		blobs["sha256:"+path.Base(h.Name)] = io.NewSectionReader(f, offset, h.Size)
	}
	var doc struct{ Layers []struct{ Digest string } }
	r := blobs[manifest]
	if r == nil || r.Size() > 4<<20 {
		return errors.New("missing OCI manifest")
	}
	data, err := io.ReadAll(r)
	if err != nil || fmt.Sprintf("sha256:%x", sha256.Sum256(data)) != manifest || json.Unmarshal(data, &doc) != nil || len(doc.Layers) != len(diffs) {
		return errors.New("invalid OCI layer manifest")
	}

	closure, err := agents.LockedClientClosure(agents.ClientPlatform{OS: "linux", Architecture: "arm64", Libc: "glibc"})
	if err != nil {
		return err
	}
	protected := []string{closure.ClientRoot, "/usr/local/bin/coop-entry", "/usr/local/bin/node", "/usr/bin/setpriv"}
	for _, file := range pinnedClientFiles(closure) {
		protected = append(protected, file.path)
	}
	for i := base; i < len(diffs); i++ {
		layer := blobs[doc.Layers[i].Digest]
		if layer == nil {
			return errors.New("missing project image layer")
		}
		compressed, err := gzip.NewReader(io.NewSectionReader(layer, 0, layer.Size()))
		if err != nil {
			return err
		}
		err = checkAppleLayer(ctx, compressed, diffs[i], protected)
		if err = errors.Join(err, compressed.Close()); err != nil {
			return err
		}
	}
	return nil
}

func checkAppleLayer(ctx context.Context, src io.Reader, digest string, protected []string) error {
	hash := sha256.New()
	raw := io.TeeReader(src, hash)
	tr := tar.NewReader(raw)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := path.Join("/", h.Name)
		whiteout := strings.HasPrefix(path.Base(name), ".wh.")
		if whiteout {
			if path.Base(name) == ".wh..wh..opq" {
				name = path.Dir(name)
			} else {
				name = path.Join(path.Dir(name), strings.TrimPrefix(path.Base(name), ".wh."))
			}
		}
		for _, p := range protected {
			if name == p || strings.HasPrefix(name, p+"/") ||
				(whiteout || h.Typeflag != tar.TypeDir) && strings.HasPrefix(p, path.Clean(name+"/")+"/") ||
				name == "/" && whiteout {
				return fmt.Errorf("the project image changes a locked co:op path %q", p)
			}
		}
	}
	if _, err := io.Copy(io.Discard, raw); err != nil {
		return err
	}
	if fmt.Sprintf("sha256:%x", hash.Sum(nil)) != digest {
		return errors.New("the project image layer changed during inspection")
	}
	return nil
}
