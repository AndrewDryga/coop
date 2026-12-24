package box

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/randid"
)

type sessionWorkspace struct {
	repo, workdir, draft string
	queueViews           map[string]string
	mounts, private      []Mount
	hidden               func(string, string) bool
}

var sessionOutputFolders = []string{"tmp", "artifacts", "screenshots"}

// A container's mount table is fixed at launch. Give each claim a fresh
// directory under one writable bind and point the host-owned view at it.
// Prepare the filtered copy outside that bind before publishing the slot.
func (w sessionWorkspace) prepare(queue, id string) (string, func(string) error, error) {
	rel, err := filepath.Rel(w.repo, queue)
	if err != nil || w.queueViews[queue] == "" || !filepath.IsLocal(rel) || !validSessionComponent(id) {
		return "", nil, errors.New("invalid session assignment")
	}
	task := filepath.Join(rel, activeTaskState, id)
	check := taskOutputPolicy(w.repo, w.workdir, task, w.mounts, w.private)
	for _, name := range sessionOutputFolders {
		if err := check(name); err != nil {
			return "", nil, err
		}
	}
	sources, err := openRepositorySources(w.repo)
	if err != nil {
		return "", nil, err
	}
	defer sources.Close()
	tree, policy, err := sources.openTree(task)
	if err != nil {
		return "", nil, err
	}
	defer tree.Close()
	staging, err := os.MkdirTemp(filepath.Dir(w.draft), "claim-")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(staging)
	next := filepath.Join(staging, "next")
	if err := copySourceTree(next, tree, policy, func(name string) bool {
		top, _, _ := strings.Cut(name, "/")
		return !slices.Contains(sessionOutputFolders, top) || w.hidden(queue, filepath.Join(activeTaskState, id, name))
	}); err != nil {
		return "", nil, err
	}
	slot := filepath.Join(w.draft, randid.Hex(16))
	if err := os.Rename(next, slot); err != nil {
		return "", nil, err
	}
	return slot, check, nil
}

func validSessionComponent(name string) bool {
	return filepath.IsLocal(name) && name != "." && filepath.Base(name) == name
}

func (w sessionWorkspace) refresh(slots map[string]string, completed []string) error {
	sources, err := openRepositorySources(w.repo)
	if err != nil {
		return err
	}
	defer sources.Close()
	for queue, view := range w.queueViews {
		if err := refreshQueueNotes(sources, w.repo, queue, view, "", w.hidden); err != nil {
			return err
		}
	}
	for key, slot := range slots {
		view, id := w.queueViews[filepath.Dir(key)], filepath.Base(key)
		if view == "" || !validSessionComponent(id) || !validSessionComponent(slot) {
			return errors.New("invalid session output link")
		}
		active := filepath.Join(view, activeTaskState, id)
		if info, err := os.Lstat(active); err != nil || !info.IsDir() {
			return errors.New("missing active task view")
		}
		for _, folder := range sessionOutputFolders {
			if err := os.Symlink(filepath.Join(sessionOutputTarget, slot, folder), filepath.Join(active, folder)); err != nil {
				return err
			}
		}
	}
	for _, key := range completed {
		queue, id := filepath.Dir(key), filepath.Base(key)
		view := w.queueViews[queue]
		if view == "" || !validSessionComponent(id) {
			return errors.New("invalid completed task")
		}
		rel, err := filepath.Rel(w.repo, queue)
		if err != nil {
			return err
		}
		const archive = "99_done"
		dest := filepath.Join(view, archive)
		if err := os.Mkdir(dest, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if info, err := os.Lstat(dest); err != nil || !info.IsDir() {
			return errors.New("invalid task archive")
		}
		target := filepath.Join(dest, id)
		if info, err := os.Lstat(target); err == nil && info.IsDir() {
			continue
		}
		staging, err := os.MkdirTemp(filepath.Dir(view), "completed-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(staging)
		next := filepath.Join(staging, "next")
		tree, policy, err := sources.openTree(filepath.Join(rel, archive, id))
		if err != nil {
			return err
		}
		err = copySourceTree(next, tree, policy, func(name string) bool {
			return w.hidden(queue, filepath.Join(archive, id, name))
		})
		tree.Close()
		if err == nil {
			err = os.Rename(next, target)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
