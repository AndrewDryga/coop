package cli

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

// offerDockerfile asks before the recipe an earlier co:op wrote is replaced by this one's, and says
// where the replaced file stays. A no holds until the recipe on offer changes; the notice in the
// result keeps giving the commands.
func (a *app) offerDockerfile(ask *bufio.Scanner, repo string) error {
	next, err := scaffold.NextDockerfile(repo)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(next))
	offer := hex.EncodeToString(sum[:])
	declined := readDeclinedDockerfiles(a.cfg)
	if declined[repo] == offer {
		return nil
	}
	keep := scaffold.DockerfileCopy(repo)
	ui.Note("")
	ui.Note("An earlier co:op wrote %s, and it has no edits of yours.", project.DefaultDockerfile)
	ui.Note("This co:op's version has later fixes to how the box installs tools.")
	if keep == "" {
		ui.Note("Your last commit has the current file.")
	} else {
		ui.Note("The current file is not committed. co:op keeps it as %s.", keep)
	}
	answer, ok := askOneOK(ask, "\nWrite "+project.DefaultDockerfile+" again? [y/N]: ")
	if !ok {
		return nil // nobody answered
	}
	if ui.ConfirmationResponse(answer, false) {
		return scaffold.RewriteDockerfile(repo, keep)
	}
	if declined != nil {
		declined[repo] = offer
		writeDeclinedDockerfiles(a.cfg, declined)
	}
	return nil
}

// declinedDockerfiles is the state folder's record of the projects whose owner said no, each with the
// digest of the recipe that was offered.
type declinedDockerfiles struct {
	Version  int               `json:"version"`
	Declined map[string]string `json:"declined"`
}

const (
	declinedDockerfilesVersion = 1
	declinedDockerfilesBytes   = 1 << 20
)

func declinedDockerfilesPath(cfg *config.Config) string {
	return filepath.Join(cfg.LocalHome(), "declined-dockerfiles.json")
}

// readDeclinedDockerfiles reads that record, never through a link or waiting on a FIFO. One it cannot
// read only means the question comes again.
func readDeclinedDockerfiles(cfg *config.Config) map[string]string {
	if cfg.LocalHome() == "" {
		return nil
	}
	data, err := forkspace.ReadRecord(declinedDockerfilesPath(cfg), "declined Dockerfile record", declinedDockerfilesBytes)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}
	}
	// A decline in one project must not replace a newer or unreadable record.
	var record declinedDockerfiles
	if err != nil || json.Unmarshal(data, &record) != nil || record.Version != declinedDockerfilesVersion {
		return nil
	}
	return record.Declined
}

// writeDeclinedDockerfiles saves the record without the projects that are gone. A failure is silent:
// setup is done either way, and the question comes again.
func writeDeclinedDockerfiles(cfg *config.Config, declined map[string]string) {
	if cfg.LocalHome() == "" {
		return
	}
	for repo := range declined {
		if forkspace.ProjectGone(repo) {
			delete(declined, repo)
		}
	}
	data, err := json.Marshal(declinedDockerfiles{Version: declinedDockerfilesVersion, Declined: declined})
	if err == nil && os.MkdirAll(cfg.LocalHome(), 0o700) == nil {
		_ = config.WriteCacheFile(declinedDockerfilesPath(cfg), append(data, '\n'))
	}
}
