package networkstate

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
)

// RemoveGoneImageRecords removes what this host remembered of an image's files and folders
// (ImageFileDigests, ImageTreeDigest) once the record is older than ExecutionRetention and the
// image is not in present, every image id the runtime holds. A record says nothing about which
// daemon had the image, so one another daemon still holds may go too: that costs its next launch a
// read of the image and can never make a check pass. A nil present, a listing nobody took, removes
// nothing. It reports how many it removed.
func (e *Evidence) RemoveGoneImageRecords(ctx context.Context, present map[string]bool, now time.Time) (int, error) {
	if present == nil {
		return 0, errors.New("no listing of the images this host holds")
	}
	s := e.files
	names, err := s.recordNames()
	if err != nil {
		return 0, err
	}
	removed := 0
	var failures []error
	for _, name := range names {
		if !strings.HasPrefix(name, "imagefiles-") && !strings.HasPrefix(name, "imagetree-") || !s.recordExpired(name, now) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		var record struct{ ID, Image string }
		data, err := s.read(name)
		if err != nil || json.Unmarshal(data, &record) != nil || !imageDigest(record.Image) || present[record.Image] ||
			name != imageFilesRecord(record.ID) && name != imageTreeRecordName(record.ID) {
			continue // unreadable, not this record, or in use
		}
		if err := s.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(failures...)
}

// RemoveGoneProjectBuilds removes the build records of projects that no longer exist
// (forkspace.ProjectGone): the build a person approved, its images' records and its lock, all of
// them together once every one is older than ExecutionRetention. imageOf is the image name a
// project's builds are tagged under. A project made again at the same path asks for its first build
// again. The lock of a project with no other record goes alone at that age. It reports how many
// projects' records it removed, such a lock included.
func (e *Evidence) RemoveGoneProjectBuilds(ctx context.Context, imageOf func(project string) string, now time.Time) (int, error) {
	s := e.files
	names, err := s.recordNames()
	if err != nil {
		return 0, err
	}
	removed := 0
	var failures []error
	projects := s.projectBuildFiles(names, imageOf)
	owned := map[string]bool{}
	for project, files := range projects {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		owned[projectBuildLockName(project)] = true
		gone := func() bool {
			for _, name := range files {
				if !s.recordExpired(name, now) {
					return false
				}
			}
			return forkspace.ProjectGone(project)
		}
		if !gone() {
			continue
		}
		// Without waiting: a build that holds the lock is a project in use. A build that waits on
		// the lock as it goes only runs beside the next one, as LockProjectBuild allows.
		lock := projectBuildLockName(project)
		err := s.lockFileMode(ctx, lock, false, func() error {
			if !gone() {
				return nil
			}
			// The first goes last: it names the project, so a removal that stops halfway is finished
			// by the next pass.
			for _, name := range slices.Concat(files[1:], []string{lock, files[0]}) {
				if err := s.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			removed++
			return nil
		})
		if !errors.Is(err, errLockBusy) {
			failures = append(failures, err)
		}
	}
	// A build that ended with no record left its lock. The name is a hash, so it cannot say whose it
	// is, but an old lock nobody holds guards nothing: the project's next build makes it again.
	for _, name := range names {
		if !projectLockName.MatchString(name) || owned[name] || !s.recordExpired(name, now) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		err := s.lockFileMode(ctx, name, false, func() error {
			if err := s.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			removed++
			return nil
		})
		if !errors.Is(err, errLockBusy) {
			failures = append(failures, err)
		}
	}
	return removed, errors.Join(failures...)
}

// RemoveBuildsWithoutImages removes the build records of any project whose image is not in present,
// every image id daemon holds, once the record is older than ExecutionRetention. A project gets a
// record for each client image it was built on, and one without its image starts no box: a launch
// builds again with or without it. Only a record that names daemon is judged. It reports how many it
// removed.
func (e *Evidence) RemoveBuildsWithoutImages(ctx context.Context, daemon string, present map[string]bool, now time.Time) (int, error) {
	if daemon == "" || present == nil {
		return 0, errors.New("no listing of the images of a named daemon")
	}
	s := e.files
	names, err := s.recordNames()
	if err != nil {
		return 0, err
	}
	removed := 0
	var failures []error
	for _, name := range names {
		if !strings.HasPrefix(name, "projectbuild-") || !strings.HasSuffix(name, ".json") || !s.recordExpired(name, now) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		unused := func() (project string, ok bool) {
			var record projectBuildRecord
			data, err := s.read(name)
			if err != nil || json.Unmarshal(data, &record) != nil {
				return "", false
			}
			return record.Project, name == projectBuildRecordName(record.ID) && record.Daemon == daemon &&
				filepath.IsAbs(record.Project) && imageDigest(record.Image) && !present[record.Image]
		}
		project, ok := unused()
		if !ok {
			continue
		}
		// Under the project's lock, as a build may be replacing this record: then it is recent.
		err := s.lockFileMode(ctx, projectBuildLockName(project), false, func() error {
			if _, ok := unused(); !ok || !s.recordExpired(name, now) {
				return nil
			}
			if err := s.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			removed++
			return nil
		})
		if !errors.Is(err, errLockBusy) {
			failures = append(failures, err)
		}
	}
	return removed, errors.Join(failures...)
}

// RemoveOldBuildRefusals removes the refused builds of any project once the record is older than
// ExecutionRetention. A project gets one for each client image a build of it was refused on, and no
// launch reads those of an earlier client image again. A refusal only explains: a launch that would
// have repeated one asks for a build instead, and that build says why. It reports how many it removed.
func (e *Evidence) RemoveOldBuildRefusals(ctx context.Context, now time.Time) (int, error) {
	s := e.files
	names, err := s.recordNames()
	if err != nil {
		return 0, err
	}
	removed := 0
	var failures []error
	for _, name := range names {
		if !refusalName.MatchString(name) || !s.recordExpired(name, now) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		var record projectBuildRefusalRecord
		data, err := s.read(name)
		if err != nil || json.Unmarshal(data, &record) != nil || name != projectBuildRefusalName(record.ID) {
			continue
		}
		remove := func() error {
			if !s.recordExpired(name, now) {
				return nil
			}
			if err := s.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			removed++
			return nil
		}
		// Under the project's lock, as a build may be replacing this record: then it is recent. One
		// from an older co:op names no project to lock.
		if filepath.IsAbs(record.Project) {
			err = s.lockFileMode(ctx, projectBuildLockName(record.Project), false, remove)
		} else {
			err = remove()
		}
		if !errors.Is(err, errLockBusy) {
			failures = append(failures, err)
		}
	}
	return removed, errors.Join(failures...)
}

// appleRecordBase is the image name in the named record when co:op made it of its own image on
// Apple's container tool: "apple-stock-" for the build, "apple-smoke-" for the network check.
func (s *Store) appleRecordBase(name string) (base string, ok bool) {
	if !strings.HasPrefix(name, "projectbuild-") || !strings.HasSuffix(name, ".json") {
		return "", false
	}
	var record projectBuildRecord
	data, err := s.read(name)
	if err != nil || json.Unmarshal(data, &record) != nil || record.Project != "" {
		return "", false
	}
	if id, err := s.projectBuildID(record.Tag); err != nil || name != projectBuildRecordName(id) {
		return "", false
	}
	if base, ok := strings.CutPrefix(record.Tag, "apple-stock-"); ok {
		return base, true
	}
	return strings.CutPrefix(record.Tag, "apple-smoke-")
}

// RemoveOldAppleRecords removes what co:op recorded of its own Apple image under any other name than
// base, the one this co:op uses, once the record is older than ExecutionRetention. The name follows
// the image's definition, so an upgrade that changes it leaves two records nothing reads. An earlier
// co:op still in use after that checks its image again. It reports how many it removed.
func (e *Evidence) RemoveOldAppleRecords(ctx context.Context, base string, now time.Time) (int, error) {
	s := e.files
	names, err := s.recordNames()
	if err != nil {
		return 0, err
	}
	removed := 0
	var failures []error
	for _, name := range names {
		if !s.recordExpired(name, now) {
			continue
		}
		if recorded, ok := s.appleRecordBase(name); !ok || recorded == base {
			continue
		}
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		gone, err := s.removeExpired(name, now)
		if err != nil {
			failures = append(failures, err)
		}
		if gone {
			removed++
		}
	}
	return removed, errors.Join(failures...)
}

var refusalName = regexp.MustCompile(`^projectrefusal-[0-9a-f]{64}\.json$`)

var projectLockName = regexp.MustCompile(`^projectbuild-lock-[0-9a-f]{32}$`)

// projectBuildFiles finds the build records each project owns. First comes one that names the
// project: the approval of a person's build when there is one. A record of an older co:op names no
// project and is found by its image name. When no approved project has that name, or two do, it is in
// none of the lists.
func (s *Store) projectBuildFiles(names []string, imageOf func(project string) string) map[string][]string {
	files, images := map[string][]string{}, map[string]string{}
	present := map[string]bool{}
	for _, name := range names {
		present[name] = true
		if !strings.HasPrefix(name, "projectreview-") {
			continue
		}
		var record struct{ Project string }
		data, err := s.read(name)
		if err != nil || json.Unmarshal(data, &record) != nil || name != projectBuildReviewName(projectBuildReviewID(record.Project)) {
			continue
		}
		files[record.Project] = []string{name}
		image := imageOf(record.Project)
		if _, shared := images[image]; shared {
			images[image] = ""
		} else {
			images[image] = record.Project
		}
	}
	for _, name := range names {
		if !strings.HasPrefix(name, "projectbuild-") && !strings.HasPrefix(name, "projectrefusal-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		var record struct{ Tag, Project string }
		data, err := s.read(name)
		if err != nil || json.Unmarshal(data, &record) != nil {
			continue
		}
		id, err := s.projectBuildID(record.Tag)
		if err != nil || name != projectBuildRecordName(id) && name != projectBuildRefusalName(id) {
			continue
		}
		project := record.Project
		if !filepath.IsAbs(project) {
			image, _, _ := strings.Cut(record.Tag, ":")
			project = images[image]
		}
		if project != "" {
			files[project] = append(files[project], name)
		}
	}
	for project := range files {
		for _, name := range []string{buildTextName(project, false), buildTextName(project, true)} {
			if present[name] {
				files[project] = append(files[project], name)
			}
		}
	}
	return files
}

// recordExpired reports whether a record is a private file last written more than
// ExecutionRetention before now.
func (s *Store) recordExpired(name string, now time.Time) bool {
	info, err := s.root.Lstat(name)
	return err == nil && privateInfo(info, false) == nil && now.Sub(info.ModTime()) > ExecutionRetention
}

// removeExpired removes a record only while recordExpired holds for the very file it takes away, and
// reports whether it did. A co:op may replace the record at any moment and takes no lock for it, so
// the file is renamed first and judged under that name. A recent one goes back, unless a newer one
// already has the name.
func (s *Store) removeExpired(name string, now time.Time) (bool, error) {
	aside := ".publish-" + randid.Hex(16) // what UnretainedFiles calls a leftover, if this stops halfway
	if err := s.root.Rename(name, aside); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	expired := s.recordExpired(aside, now)
	if !expired {
		if err := s.root.Link(aside, name); err != nil && !errors.Is(err, fs.ErrExist) {
			return false, err
		}
	}
	return expired, s.root.Remove(aside)
}

func (s *Store) recordNames() ([]string, error) {
	dir, err := s.root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.Readdirnames(-1)
}
