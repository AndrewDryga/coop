package scaffold

import (
	"errors"
	"os"
	"testing"

	"github.com/AndrewDryga/coop/internal/project"
)

func TestSetProjectSSHKeepsOtherEntries(t *testing.T) {
	const file = "box:\n  memory: 4g\n  ssh:\n    # deploys\n    - host: web.example.com\n      user: deploy # only this\n    - {host: git.example.com}\ngate: make\n"
	web := &project.SSHHost{Host: "web.example.com", Port: 2222, User: "root"}
	for name, test := range map[string]struct {
		file, was string
		host      *project.SSHHost
		want      string
	}{
		"add":       {file, "", &project.SSHHost{Host: "a.example.com", Port: 22}, "box:\n  memory: 4g\n  ssh:\n    # deploys\n    - host: web.example.com\n      user: deploy # only this\n    - {host: git.example.com}\n    - host: a.example.com\ngate: make\n"},
		"change":    {file, "web.example.com:22", web, "box:\n  memory: 4g\n  ssh:\n    - host: web.example.com\n      port: 2222\n      user: root\n    - {host: git.example.com}\ngate: make\n"},
		"take out":  {file, "git.example.com:22", nil, "box:\n  memory: 4g\n  ssh:\n    # deploys\n    - host: web.example.com\n      user: deploy # only this\ngate: make\n"},
		"the first": {"gate: make\n", "", web, "gate: make\nbox:\n  ssh:\n    - host: web.example.com\n      port: 2222\n      user: root\n"},
		"the last":  {"box:\n  memory: 4g\n  ssh:\n  - host: a.example.com\n", "a.example.com:22", nil, "box:\n  memory: 4g\n"},
	} {
		repo, path := secretRepo(t, test.file, true)
		if err := SetProjectSSH(repo, settingsOf(t, repo).Digest, test.was, test.host); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got, _ := os.ReadFile(path); string(got) != test.want {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, test.want)
		}
	}
	repo, path := secretRepo(t, file, true)
	digest := settingsOf(t, repo).Digest
	if err := SetProjectSSH(repo, digest, "none.example.com:22", nil); !errors.Is(err, ErrSettingsChanged) {
		t.Errorf("an entry the file does not have = %v", err)
	}
	for name, host := range map[string]*project.SSHHost{
		"twice":      {Host: "web.example.com", Port: 22},
		"an address": {Host: "10.0.0.1", Port: 22},
		"a port":     {Host: "b.example.com", Port: 0},
		"a user":     {Host: "b.example.com", Port: 22, User: "a b"},
	} {
		if err := SetProjectSSH(repo, digest, "", host); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if got, _ := os.ReadFile(path); string(got) != file {
		t.Error("a refused change wrote the file")
	}
}

// A setting the file takes from a YAML merge is not one an edit can remove, so the removal is refused
// and never reported as done.
func TestSetProjectSSHRefusesAMergedList(t *testing.T) {
	repo, _ := secretRepo(t, "box:\n  <<:\n    ssh:\n      - host: a.example\n", true)
	settings, err := ReadProjectSettings(repo)
	if err != nil || len(settings.SSH) != 1 {
		t.Fatalf("settings = %+v, %v", settings, err)
	}
	if err := SetProjectSSH(repo, settings.Digest, "a.example:22", nil); !errors.Is(err, ErrSettingLayout) {
		t.Fatalf("removing = %v", err)
	}
}
