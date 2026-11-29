package sessionsvc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

func TestSessionSecretsReachOnlyTheSessionsPrivateFile(t *testing.T) {
	job := workerproto.JobSpec{Secrets: map[string][]string{"GH_TOKEN": {"GET https://api.github.com/user"}}}
	values := map[string]string{"GH_TOKEN": "ghp_remote_value_1"}
	if err := checkJobSecrets(job, values); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		job    workerproto.JobSpec
		values map[string]string
	}{
		"value without a secret": {workerproto.JobSpec{}, values},
		"secret without a value": {job, nil},
		"bad line":               {workerproto.JobSpec{Secrets: map[string][]string{"K": {"POST http://api.example.com/"}}}, map[string]string{"K": "sk_value_12345"}},
	} {
		if err := checkJobSecrets(c.job, c.values); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessionSecretsEnv(root, "session-one", job); err == nil || !strings.Contains(err.Error(), "create a new session") {
		t.Fatalf("a missing file = %v", err)
	}
	if err := writeSessionSecrets(root, "session-one", strings.Repeat("ab", 32), job, values); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "acp", "session-one", "controller-secrets.json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("secrets file = %v, %v", info, err)
	}
	env, err := sessionSecretsEnv(root, "session-one", job)
	if err != nil || len(env) != 1 || env[0] != box.ControllerSecretsEnv+"="+path {
		t.Fatalf("env = %q, %v", env, err)
	}
	if env, err := sessionSecretsEnv(root, "session-one", workerproto.JobSpec{}); err != nil || env != nil {
		t.Fatalf("a job without secrets got %q, %v", env, err)
	}
	// The create proves the file still holds the values its stored intent names, by digest alone.
	if err := verifySessionSecrets(root, "session-one", job, secretsDigest(values)); err != nil {
		t.Fatal(err)
	}
	if err := verifySessionSecrets(root, "session-one", job, secretsDigest(map[string]string{"GH_TOKEN": "ghp_other_value_2"})); err == nil {
		t.Fatal("a file with other values passed")
	}
	if err := removeSessionSecrets(root, "session-one"); err != nil {
		t.Fatal(err)
	}
	if err := verifySessionSecrets(root, "session-one", job, secretsDigest(values)); err == nil || !strings.Contains(err.Error(), "create the session again") {
		t.Fatalf("a missing file = %v", err)
	}
	// Rewriting a session's file gives the same decoys, so a retried create never changes them.
	_ = writeSessionSecrets(root, "session-two", strings.Repeat("ab", 32), job, values)
	first, _ := os.ReadFile(filepath.Join(root, "acp", "session-two", "controller-secrets.json"))
	_ = writeSessionSecrets(root, "session-two", strings.Repeat("ab", 32), job, values)
	second, _ := os.ReadFile(filepath.Join(root, "acp", "session-two", "controller-secrets.json"))
	if string(first) != string(second) {
		t.Fatal("rewriting the session's secrets changed them")
	}
}

func TestCreateIntentStoresNoSecretValue(t *testing.T) {
	intent := sessionCreateIntent{SessionID: "s", Secrets: map[string]string{"GH_TOKEN": "ghp_remote_value_1"}, SecretsDigest: secretsDigest(map[string]string{"GH_TOKEN": "ghp_remote_value_1"})}
	data, err := json.Marshal(intent)
	if err != nil || strings.Contains(string(data), "ghp_remote_value_1") || !strings.Contains(string(data), intent.SecretsDigest) {
		t.Fatalf("stored intent = %s, %v", data, err)
	}
}
