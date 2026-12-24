package box

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// Register before reading project settings. A concurrent approval either
// finishes before the capture or sees a writer with no published policy yet.
func (a *filesystemAdmission) registerWriter(ctx context.Context) error {
	home, err := hostFilesHome(hostFilesProject(a.record.Workspace))
	if err != nil {
		return err
	}
	return withHostFilesLock(ctx, home, a.persist)
}

type helperProtection struct {
	fixed   bool
	profile fsfilter.Profile
	flags   map[string]uint32
}

func (p helperProtection) coversName(name string) bool {
	if _, ok := hostsurface.HostFile(name); p.fixed && ok {
		return true
	}
	key := fsfilter.NormalizeName(name, p.profile)
	if p.flags[key]&(fsfilter.ReadOnly|fsfilter.Frozen|fsfilter.Secret) != 0 {
		return true
	}
	for dir := path.Dir(key); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if p.flags[dir]&(fsfilter.Frozen|fsfilter.Secret) != 0 {
			return true
		}
	}
	return false
}

func (p helperProtection) covers(h hostHelper) bool {
	if !p.coversName(h.Resolved) {
		return false
	}
	// Links holds alternating name and target, each terminated by NUL.
	links := strings.Split(h.Links, "\x00")
	for i := 0; i+1 < len(links); i += 2 {
		if !p.coversName(links[i]) {
			return false
		}
	}
	return true
}

func protectedHelpers(policy fsfilter.Policy) helperProtection {
	p := helperProtection{profile: policy.Profile, flags: map[string]uint32{}}
	for _, entries := range [][]fsfilter.Entry{policy.Entries, policy.Reserved} {
		for _, entry := range entries {
			if entry.Flags&(fsfilter.ReadOnly|fsfilter.Frozen|fsfilter.Secret) != 0 {
				p.flags[fsfilter.NormalizeName(entry.Path, p.profile)] |= entry.Flags
			}
		}
	}
	return p
}

// A named Docker volume cannot grant a writable checkout bind. Unknown
// mount types are not evidence that a service is read-only.
func serviceBindsReadOnly(volumes []any) bool {
	for _, raw := range volumes {
		v, ok := raw.(map[string]any)
		if !ok {
			return false
		}
		switch v["type"] {
		case "bind":
			if _, writable := serviceVolumeTargetAccess(v); writable {
				return false
			}
		case "volume", "tmpfs":
		default:
			return false
		}
	}
	return true
}

// Include retained services and admissions still being prepared. A record
// without a policy protects no new program until the snapshot is ready.
func filesystemWriters(repo string) ([]helperProtection, error) {
	state, err := serviceStateRoot("filesystem")
	if err != nil {
		return nil, err
	}
	dirs, err := os.ReadDir(state)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var writers []helperProtection
	for _, d := range dirs {
		if !d.IsDir() || !strings.HasPrefix(d.Name(), "coop-fs-") {
			continue
		}
		dir := filepath.Join(state, d.Name())
		record, err := readFilesystemRecord(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if record.ReadOnlyService || hostFilesProject(record.Workspace) != repo {
			continue
		}
		r, err := safefile.OpenRoot(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		body, err := safefile.ReadRegular(r, "policy.json", 32<<20)
		r.Close()
		var admission fsfilter.Admission
		if err != nil || json.Unmarshal(body, &admission) != nil || len(admission.Roots) == 0 {
			writers = append(writers, helperProtection{})
			continue
		}
		writers = append(writers, protectedHelpers(admission.Roots[0]))
	}
	return writers, nil
}

// A box that started under the old settings may still be able to edit a
// newly named program. Do not grant a lasting permission to that writer.
func holdWritableHelpers(repo, home string, changes []HostFileChange, active []hostFilesManifest) {
	if !slices.ContainsFunc(changes, func(c HostFileChange) bool { return c.Applicable() && len(c.helpers) > 0 }) {
		return
	}
	writers, err := filesystemWriters(repo)
	if hasMountWriter(home) {
		writers = append(writers, helperProtection{})
	}
	for _, m := range active {
		guarded := helperProtection{profile: m.Profile, flags: map[string]uint32{}, fixed: true}
		for _, paths := range [][]string{m.Guarded, m.Protected} {
			for _, rel := range paths {
				guarded.flags[fsfilter.NormalizeName(rel, m.Profile)] = fsfilter.ReadOnly
			}
		}
		writers = append(writers, guarded)
	}
	for i := range changes {
		c := &changes[i]
		if !c.Applicable() {
			continue
		}
		for _, h := range c.helpers {
			if err != nil {
				c.hold("co:op could not check which running boxes can edit " + h.Name)
				break
			}
			if slices.ContainsFunc(writers, func(p helperProtection) bool { return !p.covers(h) }) {
				c.hold("waiting for boxes or services that can still edit " + h.Name + " to finish. Review again with coop approve")
				break
			}
		}
	}
}

// Mount-based workers have no proposal manifest. Hold a shared lock for
// their lifetime so a running writer cannot go missing from another review.
func registerMountWriter(ctx context.Context, repo string) (*os.File, error) {
	home, err := hostFilesHome(hostFilesProject(repo))
	if err != nil {
		return nil, err
	}
	var live *os.File
	err = withHostFilesLock(ctx, home, func() error {
		f, err := os.OpenFile(filepath.Join(home, "mount-writers"), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0600)
		if err != nil {
			return err
		}
		if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
			f.Close()
			return err
		}
		live = f
		return nil
	})
	return live, err
}

func hasMountWriter(home string) bool {
	f, err := os.OpenFile(filepath.Join(home, "mount-writers"), os.O_RDWR|unix.O_NOFOLLOW, 0)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil
}
