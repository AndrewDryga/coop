package box

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsidentity"
	"github.com/AndrewDryga/coop/internal/networkstate"
)

func admitIsolatedOptions(cfg *config.Config, spec RunSpec, apple bool) error {
	parents, err := isolatedMountParents(spec)
	if err != nil || len(parents) == 0 || spec.gateMounts().preview {
		return err
	}
	options, err := limitedExtraArgs(cfg.ExtraRunArgs, spec.ExtraArgs, true)
	if err != nil {
		return fmt.Errorf("isolated launch runtime arguments: %w", err)
	}
	if apple {
		if err := checkAppleOptions(options); err != nil {
			return err
		}
	}
	for i := 0; i+1 < len(options); i += 2 {
		if options[i] != "-v" {
			continue
		}
		parts := strings.Split(options[i+1], ":")
		if len(parts) < 2 || len(parts) > 3 {
			return errors.New("isolated runtime mount has an ambiguous descriptor")
		}
		if len(parts) == 3 {
			if _, err := checkedVolumeModes("isolated fork", parts[0], parts[2], looksLikePath(parts[0])); err != nil {
				return err
			}
		}
	}
	return nil
}

// isolatedSourceChanged is a refusal that another look may clear: an entry that was listed and then
// gone, or a file with a second name. A box that works in the fork while another one starts makes
// both all the time. Git removes its lock and temporary files, and gives a new object its name by
// hard link before it removes the temporary one. Beside a box that commits and repacks, 38 of
// 333497 scans met one. The message is the refusal's own, for when every pass meets it.
type isolatedSourceChanged struct{ refusal error }

func (e isolatedSourceChanged) Error() string { return e.refusal.Error() }
func (e isolatedSourceChanged) Unwrap() error { return e.refusal }

// isolatedScanPause is how long the scan waits before another pass, so the passes do not all fall
// inside the one moment Git needs to finish publishing a file.
var isolatedScanPause = 2 * time.Millisecond

// A socket mount is host IPC even when read-only. Check whole directory sources too;
// a friendly directory name must not conceal another daemon's control socket.
func checkIsolatedControlSource(source string, markers map[string]os.FileInfo) error {
	return scanIsolatedControlSource(source, markers, filepath.WalkDir)
}

// scanIsolatedControlSource is checkIsolatedControlSource with the walk a test can step through.
// A pass that met something another look may clear is discarded and everything is scanned again,
// three passes at most. A pass counts only when it met nothing wrong anywhere, so a shared inode
// that stays is refused as before, and host IPC or a device is refused at once.
func scanIsolatedControlSource(source string, markers map[string]os.FileInfo, walk func(string, fs.WalkDirFunc) error) error {
	canonical, err := resolveAuthorityPath(source)
	if err != nil {
		return err
	}
	for _, control := range runtimeControlPaths {
		real, err := resolveExisting(control)
		if err != nil {
			return err
		}
		if canonical == real || pathContains(canonical, real) || control != "/" && pathContains(real, canonical) {
			return fmt.Errorf("isolated fork mount %q exposes runtime or kernel control at %q", source, control)
		}
	}
	for pass := range 3 {
		if pass > 0 {
			time.Sleep(time.Duration(pass) * isolatedScanPause)
		}
		err = scanIsolatedControlSourceOnce(source, canonical, markers, walk)
		if !errors.As(err, new(isolatedSourceChanged)) {
			return err
		}
	}
	return err
}

func scanIsolatedControlSourceOnce(source, canonical string, markers map[string]os.FileInfo, walk func(string, fs.WalkDirFunc) error) error {
	count := 0
	return walk(canonical, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			// Docker may interpret a VM-only bind or volume path that does not
			// exist on the host. Missing/unreadable is unknown content, not empty.
			refusal := fmt.Errorf("inspect isolated mount %q for host IPC; use an inspectable independent source: %w", source, err)
			if errors.Is(err, os.ErrNotExist) && path != canonical {
				return isolatedSourceChanged{refusal} // a folder removed after it was listed
			}
			return refusal
		}
		count++
		if count > 1<<20 {
			return errors.New("isolated mount exceeds the host IPC inspection limit")
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			return isolatedSourceChanged{err} // removed after it was listed
		}
		if err != nil {
			return err
		}
		if info.Mode()&(os.ModeSocket|os.ModeNamedPipe|os.ModeDevice) != 0 {
			return fmt.Errorf("isolated fork mount %q contains host IPC or a device at %q", source, path)
		}
		if info.Mode().IsRegular() {
			stat, ok := info.Sys().(*syscall.Stat_t)
			marker := markers[path]
			refusal := fmt.Errorf("isolated fork mount %q contains a shared file inode at %q; use an independent copy", source, path)
			if !ok {
				return refusal
			}
			if stat.Nlink != 1 && (stat.Nlink != 2 || marker == nil || !os.SameFile(marker, info)) {
				return isolatedSourceChanged{refusal}
			}
		}
		return nil
	})
}

// Only exact public markers proved against their inaccessible private half may
// share an inode. An identically named external file never gets this exception.
func isolatedSharedMarkers(spec RunSpec, networkPath string) (map[string]os.FileInfo, error) {
	workspace, err := filepath.EvalSymlinks(spec.Repo)
	if err != nil {
		return nil, err
	}
	markers := map[string]os.FileInfo{}
	for _, name := range identityMarkers {
		path := filepath.Join(workspace, name)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		if markers[path], err = identityMarkerInfo(workspace, name, networkPath); err != nil {
			return nil, err
		}
	}
	return markers, nil
}

// identityMarkers are the files co:op itself links into a project. The other name of each is in
// co:op's private state.
var identityMarkers = []string{forkspace.GenerationMarkerName, networkstate.ProjectApprovalMarker, serviceApprovalMarker}

// identityMarkerInfo proves one of identityMarkers against its private half and returns the file.
// It fails for a copy, and for a file with a third name. An empty networkPath is the usual one.
func identityMarkerInfo(workspace, name, networkPath string) (os.FileInfo, error) {
	switch name {
	case forkspace.GenerationMarkerName:
		repo, identity, err := forkspace.ResolveProjectBinding(workspace)
		if err != nil || identity == nil {
			return nil, errors.Join(errors.New("isolated workspace marker has no generation binding"), err)
		}
		return forkspace.GenerationMarkerInfo(repo, *identity)
	case networkstate.ProjectApprovalMarker:
		if networkPath == "" {
			var err error
			if networkPath, err = NetworkStatePath(); err != nil {
				return nil, err
			}
		}
		store, err := networkstate.OpenExisting(networkPath, []string{workspace})
		if err != nil {
			return nil, err
		}
		info, err := store.ProjectMarkerInfo(workspace)
		return info, errors.Join(err, store.Close())
	case serviceApprovalMarker:
		anchor, err := serviceApprovalAnchor(workspace, false)
		if err != nil {
			return nil, err
		}
		path, err := serviceApprovalRoot()
		if err != nil {
			return nil, err
		}
		private, err := os.OpenRoot(path)
		if err != nil {
			return nil, err
		}
		info, err := fsidentity.MarkerInfo(serviceAnchorBinding(workspace, anchor, private))
		return info, errors.Join(err, private.Close())
	}
	return nil, fmt.Errorf("%q is no identity marker", name)
}
