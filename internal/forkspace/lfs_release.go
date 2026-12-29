package forkspace

import (
	"context"
	"maps"
	"slices"
)

// WithheldLFSFile is a payload that boxes do not get, with the files of HEAD that point to it.
type WithheldLFSFile struct {
	SHA256 string   `json:"sha256"`
	Paths  []string `json:"paths"`
}

// WithheldLFSList is what boxes do not get from the project now, sorted by hash.
func WithheldLFSList(ctx context.Context, repository string) ([]WithheldLFSFile, error) {
	withheld, err := readWithheldLFS(ctx, repository)
	if err != nil || len(withheld) == 0 {
		return nil, err
	}
	paths := map[string][]string{}
	if head, err := gitOutputContext(ctx, repository, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		if err := visitTreeLFSPointers(ctx, repository, head, func(p LFSPointer) error {
			if withheld[p.OID] {
				paths[p.OID] = append(paths[p.OID], p.Path)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	var files []WithheldLFSFile
	for _, oid := range slices.Sorted(maps.Keys(withheld)) {
		files = append(files, WithheldLFSFile{SHA256: oid, Paths: append([]string{}, paths[oid]...)})
	}
	return files, ctx.Err()
}

// ReleaseWithheldLFS takes one payload off the record. Only a person may decide it: the caller asks them.
func ReleaseWithheldLFS(ctx context.Context, repository, oid string) error {
	return changeWithheldLFS(ctx, repository, func(withheld map[string][]string) error {
		delete(withheld, oid)
		return nil
	})
}
