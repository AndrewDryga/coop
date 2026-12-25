package box

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"

	"github.com/AndrewDryga/coop/internal/config"
)

// A killed publisher leaves numbered copies. Preserve the mapping before the
// first write, including the case where the box edits its proposal again.
// This record is for recovery only. A retry always judges live files against
// the box manifest and requires a fresh matching review.
type hostFileBackup struct {
	Box, Path, Operation            string
	Previous, Candidate, HeldPrefix string
	BaseSHA256, CandidateSHA256     string
	BaseMode, Mode                  os.FileMode
	Applied                         bool
	Helpers                         []hostHelper
}

type hostFilePublication struct {
	Project, Digest, Checkout string
	Parents                   hostFileParents
	Files                     []hostFileBackup
}

func (r HostFilesReview) saveBackups(stage string, changes []HostFileChange, applied []bool) error {
	if len(changes) == 0 {
		return nil
	}
	record := hostFilePublication{Project: r.Repo, Digest: r.Digest(), Checkout: r.checkout, Parents: r.parents}
	for i, c := range changes {
		file := hostFileBackup{Box: c.Box, Path: c.Path, Operation: c.Operation,
			HeldPrefix: filepath.Join(publishDir, hostFileSlotPrefix(c.Path)),
			BaseSHA256: c.BaseSHA256, CandidateSHA256: c.CandidateSHA256,
			BaseMode: c.BaseMode, Mode: c.Mode, Applied: applied[i], Helpers: c.helpers}
		if c.BaseSHA256 != "" && !file.Applied {
			file.Previous = filepath.Base(previousHostFile(stage, i))
		}
		if c.CandidateSHA256 != "" {
			file.Candidate = strconv.Itoa(i)
		}
		record.Files = append(record.Files, file)
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomicMode(filepath.Join(stage, "manifest.json"), append(data, '\n'), 0600)
}
