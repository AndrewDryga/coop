package box

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// A stopped service still needs its original mounts on restart. Hold the
// project lock from selection through Compose create. Never resolve a raw
// config from the writable project a second time on a daemon restart.
type serviceGitStore struct {
	matched       bool
	inputs        map[string]string
	rt            runtime.Runtime
	project, root string
	lock          *os.File
}

func openServiceGitStore(ctx context.Context, rt runtime.Runtime, project string, create bool) (*serviceGitStore, error) {
	if !rt.IsDocker() {
		return nil, nil
	}
	base, err := serviceStateRoot("service-git")
	if err != nil {
		return nil, err
	}
	base = filepath.Join(base, fmt.Sprintf("%x", sha256.Sum256([]byte(project))))
	if !create {
		if _, err := os.Lstat(base); os.IsNotExist(err) {
			return nil, nil
		}
	}
	endpoint, daemon := rt.ComposeBinding()
	if endpoint == "" || daemon == "" {
		rt, err = rt.FreezeCompose(ctx)
		if err != nil {
			return nil, err
		}
		endpoint, daemon = rt.ComposeBinding()
	}
	if endpoint == "" || daemon == "" || project == "" {
		return nil, errors.New("missing service Git mount owner")
	}
	root := filepath.Join(base, fmt.Sprintf("%x", sha256.Sum256([]byte(endpoint+"\x00"+daemon))))
	if create {
		if err := os.MkdirAll(root, 0700); err != nil {
			return nil, err
		}
	}
	root, err = filepath.EvalSymlinks(root)
	if !create && os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lock, err := safefile.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	if err := flockWait(ctx, lock, unix.LOCK_EX); err != nil {
		lock.Close()
		return nil, err
	}
	return &serviceGitStore{rt: rt, root: root, project: project, lock: lock}, nil
}

// A failed inventory never means no consumers. Only a generated directory
// on the same frozen daemon can be removed, never a project-supplied path.
func (s *serviceGitStore) reap(ctx context.Context) error {
	entries, err := os.ReadDir(s.root)
	if err != nil || len(entries) == 0 {
		return err
	}
	mounts, err := s.rt.MountSourcesByLabel(ctx, composeProjectLabel, s.project)
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for src := range mounts {
		// Desktop daemons may translate the host prefix.
		for _, part := range strings.Split(filepath.ToSlash(src), "/") {
			if strings.HasPrefix(part, "session-") {
				live[part] = true
			}
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || live[name] || !strings.HasPrefix(name, "session-") {
			continue
		}
		if err := retireServiceGitDir(ctx, filepath.Join(s.root, name)); err != nil {
			return err
		}
	}
	return nil
}

func (s *serviceGitStore) close() error {
	if s == nil || s.lock == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := errors.Join(s.reap(ctx), s.lock.Close())
	s.lock = nil
	return err
}

func retireServiceGit(ctx context.Context, rt runtime.Runtime, project string) error {
	store, err := openServiceGitStore(ctx, rt, project, false)
	if err != nil {
		return err
	}
	return store.close()
}
