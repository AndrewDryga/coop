package box

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// PrepareControllerServiceFiles runs once, before publishing a new private writable
// workspace. A service can run as a different uid. Restore only the read bits of
// tracked, visible, read-only file mounts, never those of a seed or an adopted fork.
func PrepareControllerServiceFiles(ctx context.Context, repository, workspace, compose string) error {
	file := filepath.Join(workspace, compose)
	data, err := readRepositoryRegularFileNoFollow(repository, compose, maxComposeFileBytes)
	if err != nil || validateComposeData(data, file, workspace, false) != nil || validateControllerServices(data) != nil {
		// The normal launch path owns the diagnostic for an invalid Compose file.
		return nil
	}
	var doc composeDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	root, err := safefile.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	names, err := activeServiceNames(doc, nil)
	if err != nil {
		return err
	}
	// A writable binding of the same file wins, even through another spelling.
	var writable []os.FileInfo
	for _, svc := range doc.Services {
		for _, v := range svc.Volumes {
			src, _ := bindSourceTarget(v)
			if _, rw := serviceVolumeTargetAccess(v); rw && serviceVolumeIsBind(v, src) {
				info, err := os.Stat(serviceBindPath(file, src))
				if err == nil {
					writable = append(writable, info)
				} else if !os.IsNotExist(err) {
					return err
				}
			}
		}
	}
	hidden := NewShadowDecider(workspace)
	for _, name := range names {
		for _, v := range doc.Services[name].Volumes {
			src, _ := bindSourceTarget(v)
			absolute := serviceBindPath(file, src)
			if _, rw := serviceVolumeTargetAccess(v); rw || !serviceVolumeIsBind(v, src) {
				continue
			}
			rel, ok := workspaceSubpath(absolute, workspace)
			if !ok || rel == "." {
				continue
			}
			path := filepath.ToSlash(rel)
			if skip, err := hidden(path); err != nil || skip {
				continue
			}
			if err := serviceFileReadBits(ctx, root, workspace, path, writable); err != nil {
				return fmt.Errorf("prepare service mount %q: %w", path, err)
			}
		}
	}
	return nil
}

func serviceFileReadBits(ctx context.Context, root *os.File, workspace, path string, writable []os.FileInfo) error {
	file, err := safefile.OpenRegular(root, filepath.FromSlash(path))
	if err != nil {
		return nil
	} // Never follow links or change directories.
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	for _, other := range writable {
		if os.SameFile(info, other) {
			return nil
		}
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 || info.Mode().Perm()&0044 == 0044 {
		return nil
	}
	cmd, err := forkspace.GitCommand(ctx, workspace, "ls-files", "--stage", "-z", "--", ":(literal)"+path)
	if err != nil {
		return err
	}
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	header, name, ok := strings.Cut(string(out), "\t")
	fields := strings.Fields(header)
	if !ok || name != path+"\x00" || len(fields) != 3 || fields[0] != "100644" || fields[2] != "0" {
		return nil
	}
	same, err := forkspace.MatchesGitBlob(ctx, file, fields[1], make([]byte, 128<<10))
	if err != nil || !same {
		return err
	}
	return file.Chmod(info.Mode().Perm() | 0044)
}
