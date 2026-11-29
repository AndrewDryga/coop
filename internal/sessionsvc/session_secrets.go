package sessionsvc

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// A remote session's secrets: the job (controller authority, bound by its digest) lists what each
// may be used for, and the create request carries the values. Both meet only in one owner-only file
// in the session's private folder, written before the create's intent is stored, which the box's run
// hands to its broker. The intent and the session record keep only a digest of the values.

const sessionSecretsFile = "controller-secrets.json"

// sessionSecretsPath is the file in the session's private folder, under the resolved state root the
// session's children use.
func sessionSecretsPath(stateRoot, sessionID string) string {
	if resolved, err := filepath.EvalSymlinks(stateRoot); err == nil {
		stateRoot = resolved
	}
	return filepath.Join(stateRoot, "acp", sessionID, sessionSecretsFile)
}

// checkJobSecrets refuses values that do not match the job's secrets exactly and lines no broker
// could enforce. A provider's own host is refused per run, where the run's agent is known.
func checkJobSecrets(job workerproto.JobSpec, values map[string]string) error {
	if len(job.Secrets) == 0 && len(values) == 0 {
		return nil
	}
	_, err := box.NewControllerSecrets("", "", job.Secrets, values)
	return err
}

// secretsDigest identifies the values a create carried, so the stored intent can name them without
// holding them.
func secretsDigest(values map[string]string) string {
	if len(values) == 0 {
		return ""
	}
	data, _ := json.Marshal(values) // keys sorted
	defer clear(data)
	sum := sha256.Sum256(append([]byte("coop-session-secrets-v1\x00"), data...))
	return hex.EncodeToString(sum[:])
}

// writeSessionSecrets saves the session's secrets file before the create's intent is stored, so the
// values live in this one owner-only file and never in the session database.
func writeSessionSecrets(stateRoot, sessionID, jobDigest string, job workerproto.JobSpec, values map[string]string) error {
	if len(job.Secrets) == 0 {
		return nil
	}
	if stateRoot == "" || !validSessionPathComponent(sessionID) {
		return errors.New("session secrets need the session's private folder")
	}
	document, err := box.NewControllerSecrets(jobDigest, sessionID, job.Secrets, values)
	if err != nil {
		return err
	}
	data, err := json.Marshal(document)
	if err != nil {
		return err
	}
	defer clear(data)
	path := sessionSecretsPath(stateRoot, sessionID)
	if err := ensureNoSymlinkPath(filepath.Dir(path)); err != nil {
		return err
	}
	if err := ensurePrivateDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	return writeCredentialArtifact(path, data)
}

// verifySessionSecrets proves the file a create wrote is still there and holds the values its
// intent names, before the session is recorded.
func verifySessionSecrets(stateRoot, sessionID string, job workerproto.JobSpec, digest string) error {
	if len(job.Secrets) == 0 {
		return nil
	}
	data, ok, err := readCredentialArtifact(sessionSecretsPath(stateRoot, sessionID))
	if err != nil || !ok {
		return errors.New("this create's secrets are missing; create the session again to supply them")
	}
	defer clear(data)
	var document box.ControllerSecrets
	if json.Unmarshal(data, &document) != nil {
		return errors.New("this create's secrets file is unreadable")
	}
	values := map[string]string{}
	for _, secret := range document.Secrets {
		values[secret.Name] = secret.Value
	}
	if secretsDigest(values) != digest {
		return errors.New("this create's secrets file does not hold the values it was given")
	}
	return nil
}

// removeSessionSecrets deletes a create's secrets file once no session will use it.
func removeSessionSecrets(stateRoot, sessionID string) error {
	if stateRoot == "" || !validSessionPathComponent(sessionID) {
		return nil
	}
	if err := os.Remove(sessionSecretsPath(stateRoot, sessionID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// sessionSecretsEnv names the session's secrets file for a child, when its job has secrets. A job
// whose file is gone cannot start: its app would run with decoys nobody swaps.
func sessionSecretsEnv(stateRoot, sessionID string, job workerproto.JobSpec) ([]string, error) {
	if len(job.Secrets) == 0 {
		return nil, nil
	}
	path := sessionSecretsPath(stateRoot, sessionID)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("this session's secrets are missing; create a new session to supply them again")
	}
	return []string{box.ControllerSecretsEnv + "=" + path}, nil
}
