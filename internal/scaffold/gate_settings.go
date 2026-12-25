package scaffold

import (
	"errors"
	"os"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/safefile"
)

func stockGate(repo, name, want string) bool {
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return false
	}
	defer root.Close()
	body, err := safefile.ReadRegular(root, name, int64(len(want)))
	return err == nil && string(body) == want
}

// GateSettings is the exact settings file that enables a project's commit gate.
type GateSettings struct {
	Path, Program string
	Data          []byte
	Mode          os.FileMode
}

func ProjectGate(provider string) (GateSettings, error) {
	ag, ok := agents.Get(provider)
	if !ok {
		return GateSettings{}, errors.New("unknown provider for commit gate")
	}
	layout := ag.Scaffold().Project
	if layout.CommitGatePath == "" || len(layout.Files) != 1 {
		return GateSettings{}, errors.New("unknown settings for commit gate")
	}
	f := layout.Files[0]
	data, err := templates.ReadFile(f.Template)
	return GateSettings{Path: f.Path, Program: layout.CommitGatePath, Data: data, Mode: f.Mode}, err
}

// GeneratedGate returns the exact content setup would install.
func GeneratedGate(provider string, langs []string) string {
	ag, ok := agents.Get(provider)
	if !ok || ag.Scaffold().CommitGate == nil {
		return ""
	}
	gate := ag.Scaffold().CommitGate
	return gate.Prefix + gateBody(langs, gate.FailureCode) + gate.Suffix
}
