package box

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
)

func writeControllerSecrets(t *testing.T, digest string, mode os.FileMode) string {
	t.Helper()
	document, err := NewControllerSecrets(digest, "session-one", map[string][]string{"GH_TOKEN": {"GET  https://API.github.com/user"}}, map[string]string{"GH_TOKEN": "ghp_remote_value_1"})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(document)
	path := filepath.Join(t.TempDir(), "controller-secrets.json")
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNewControllerSecretsNeedsOneValuePerSecret(t *testing.T) {
	lines := map[string][]string{"GH_TOKEN": {"GET https://api.github.com/user"}}
	for name, values := range map[string]map[string]string{
		"missing": {},
		"extra":   {"GH_TOKEN": "ghp_remote_value_1", "OTHER": "other_value_1"},
		"short":   {"GH_TOKEN": "short"},
		"decoy":   {"GH_TOKEN": "coop_decoy_GH_TOKEN_x"},
	} {
		if _, err := NewControllerSecrets("", "session-one", lines, values); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewControllerSecrets("", "session-one", map[string][]string{"GH_TOKEN": {"GET http://api.github.com/"}}, map[string]string{"GH_TOKEN": "ghp_remote_value_1"}); err == nil {
		t.Error("a line no broker can enforce was accepted")
	}
}

// A remote job's run takes its secrets from its controller's file, bound to its job, never from this
// machine's store or approvals.
func TestControllerJobUsesItsControllersSecrets(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	t.Setenv(ControllerJobEnv, digest)
	t.Setenv(ControllerSecretsEnv, writeControllerSecrets(t, digest, 0o600))
	cfg := &config.Config{ConfigDir: t.TempDir(), BoxHome: filepath.Join(t.TempDir(), "coop"), Egress: "filtered"}
	run, _, err := attachProjectSecrets(cfg, RunSpec{ControllerJob: true, Repo: t.TempDir()}, &project.Project{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if run == nil || len(run.secrets) != 1 || run.secrets[0].value != "ghp_remote_value_1" || !strings.HasPrefix(run.secrets[0].decoy, "coop_decoy_GH_TOKEN_") ||
		run.secrets[0].lines[0].String() != "GET https://api.github.com/user" || len(run.pins) != 1 {
		t.Fatalf("run = %+v", run)
	}
	t.Setenv(ControllerJobEnv, strings.Repeat("cd", 32))
	if _, _, err := attachProjectSecrets(cfg, RunSpec{ControllerJob: true, Repo: t.TempDir()}, &project.Project{}, ""); err == nil || !strings.Contains(err.Error(), "another job") {
		t.Fatalf("another job's secrets = %v", err)
	}
	t.Setenv(ControllerJobEnv, digest)
	t.Setenv(ControllerSecretsEnv, writeControllerSecrets(t, digest, 0o644))
	if _, _, err := attachProjectSecrets(cfg, RunSpec{ControllerJob: true, Repo: t.TempDir()}, &project.Project{}, ""); err == nil {
		t.Fatal("a readable secrets file was accepted")
	}
	t.Setenv(ControllerSecretsEnv, "")
	if run, _, err := attachProjectSecrets(cfg, RunSpec{ControllerJob: true, Repo: t.TempDir()}, &project.Project{Box: project.Box{Secrets: project.Secrets{"X": {Requests: []string{"GET https://a.example.com/"}}}}}, ""); err != nil || run != nil {
		t.Fatalf("a job without controller secrets used the repository's: %+v, %v", run, err)
	}
}
