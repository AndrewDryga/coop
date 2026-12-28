package networkstate

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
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
// again. It reports how many projects' records it removed.
func (e *Evidence) RemoveGoneProjectBuilds(ctx context.Context, imageOf func(project string) string, now time.Time) (int, error) {
	s := e.files
	names, err := s.recordNames()
	if err != nil {
		return 0, err
	}
	removed := 0
	var failures []error
	for project, files := range s.projectBuildFiles(names, imageOf) {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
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
			// The review goes last: it alone names the project, so a removal that stops halfway is
			// finished by the next pass.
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
	return removed, errors.Join(failures...)
}

// projectBuildFiles finds, for each project whose build a person approved, that approval's name,
// first, and the other build records it owns. A record of no such project, or of an image name two of
// them share, is in none of the lists, since nothing says which project it is for.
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
	for project := range files {
		for _, name := range []string{buildTextName(project, false), buildTextName(project, true)} {
			if present[name] {
				files[project] = append(files[project], name)
			}
		}
	}
	for _, name := range names {
		if !strings.HasPrefix(name, "projectbuild-") && !strings.HasPrefix(name, "projectrefusal-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		var record struct{ Tag string }
		data, err := s.read(name)
		if err != nil || json.Unmarshal(data, &record) != nil {
			continue
		}
		id, err := s.projectBuildID(record.Tag)
		if err != nil || name != projectBuildRecordName(id) && name != projectBuildRefusalName(id) {
			continue
		}
		image, _, _ := strings.Cut(record.Tag, ":")
		if project := images[image]; project != "" {
			files[project] = append(files[project], name)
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

func (s *Store) recordNames() ([]string, error) {
	dir, err := s.root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.Readdirnames(-1)
}
