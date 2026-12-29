package forkspace

import (
	"context"
	"fmt"
	"maps"
	"slices"
)

// WithheldLFSFile is a payload that boxes do not get, with the files of HEAD that point to it.
type WithheldLFSFile struct {
	SHA256 string   `json:"sha256"`
	Paths  []string `json:"paths"`
}

// WithheldLFSList is what boxes do not get from the project now, sorted by hash. waits says why they get none
// of its Git LFS files at all, or is "".
func WithheldLFSList(ctx context.Context, repository string) (files []WithheldLFSFile, waits string, err error) {
	payloads, err := readWithheldLFSWithin(ctx, repository, PayloadTimeLimit)
	if reason := payloads.unread.reason(); reason != nil {
		waits = reason.Error()
	}
	withheld := payloads.listed
	if err != nil || len(withheld) == 0 {
		return nil, waits, err
	}
	paths := map[string][]string{}
	if head, err := gitOutputContext(ctx, repository, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		if err := visitLFSBlobs(ctx, repository, head, nil, nil, func(p LFSPointer) error {
			for oid := range lfsPayloads(p.data) {
				if withheld[oid] {
					paths[oid] = append(paths[oid], p.Path)
				}
			}
			return nil
		}); err != nil {
			return nil, waits, err
		}
	}
	for _, oid := range slices.Sorted(maps.Keys(withheld)) {
		files = append(files, WithheldLFSFile{SHA256: oid, Paths: append([]string{}, paths[oid]...)})
	}
	return files, waits, ctx.Err()
}

// ReleaseWithheldLFS gives one payload to boxes, also when a box names it again later. Only a person may
// decide it: the caller asks them.
func ReleaseWithheldLFS(ctx context.Context, repository, oid string) error {
	if _, err := recordForkPointersWithin(ctx, repository, PayloadTimeLimit); err != nil {
		return err
	}
	return changeLFSRecord(ctx, repository, func(record lfsRecord) error {
		if _, listed := record.withheld[oid]; !listed && !record.released[oid] {
			return fmt.Errorf("co:op does not keep the Git LFS file %s from boxes any more", oid)
		}
		record.released[oid] = true
		return nil
	})
}
