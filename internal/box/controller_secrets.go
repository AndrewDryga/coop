package box

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"syscall"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/project"
)

// A remote session's secrets come from its controller, the authority for the job, never from the
// worker's store or the repository: the job's digest binds the request lines (workerproto JobSpec
// Secrets), and the create request carries the values beside it. The session daemon writes both,
// with a decoy per secret, to one owner-only file in the session's private folder and names it in
// ControllerSecretsEnv; the box's run reads it and hands the values only to its broker.

const (
	ControllerSecretsEnv     = "COOP_CONTROLLER_SECRETS"
	controllerSecretsVersion = 1
)

// ControllerSecrets is that file.
type ControllerSecrets struct {
	Version   int                `json:"version"`
	JobDigest string             `json:"job_digest"`
	Secrets   []ControllerSecret `json:"secrets"`
}

type ControllerSecret struct {
	Name  string   `json:"name"`
	Decoy string   `json:"decoy"`
	Value string   `json:"value"`
	Lines []string `json:"lines"`
}

// NewControllerSecrets checks a job's secrets and their values and gives each a decoy derived from
// session, so writing the same session's file twice gives the same bytes and a running session never
// sees its decoy change.
func NewControllerSecrets(jobDigest, session string, lines map[string][]string, values map[string]string) (ControllerSecrets, error) {
	if !slices.Equal(slices.Sorted(maps.Keys(lines)), slices.Sorted(maps.Keys(values))) {
		return ControllerSecrets{}, errors.New("secrets must give exactly one value for each secret job.secrets names")
	}
	document := ControllerSecrets{Version: controllerSecretsVersion, JobDigest: jobDigest}
	for _, name := range slices.Sorted(maps.Keys(lines)) {
		sum := sha256.Sum256([]byte("coop-controller-decoy-v1\x00" + session + "\x00" + name))
		secret := ControllerSecret{Name: name, Decoy: secretDecoyPrefix + name + "_" + hex.EncodeToString(sum[:16]), Value: values[name]}
		for _, text := range lines[name] {
			line, err := egress.ParseRequestLine(text)
			if err != nil {
				return ControllerSecrets{}, fmt.Errorf("job secret %s line %q %w", name, text, err)
			}
			secret.Lines = append(secret.Lines, line.String())
		}
		document.Secrets = append(document.Secrets, secret)
	}
	if _, err := document.runSecrets(); err != nil {
		return ControllerSecrets{}, err
	}
	return document, nil
}

// runSecrets validates the document as the broker will use it.
func (d ControllerSecrets) runSecrets() ([]nativeRunSecret, error) {
	if d.Version != controllerSecretsVersion || len(d.Secrets) > 16 {
		return nil, errors.New("the session's secrets document is invalid")
	}
	var out []nativeRunSecret
	for i, secret := range d.Secrets {
		if err := project.CheckSecretName(secret.Name); err != nil {
			return nil, fmt.Errorf("job secret %q %w", secret.Name, err)
		}
		if i > 0 && d.Secrets[i-1].Name >= secret.Name {
			return nil, errors.New("the session's secrets document is invalid")
		}
		if err := checkSecretValue(secret.Name, []byte(secret.Value)); err != nil {
			return nil, err
		}
		if len(secret.Decoy) != len(secretDecoyPrefix)+len(secret.Name)+33 || secret.Decoy[:len(secretDecoyPrefix)] != secretDecoyPrefix {
			return nil, errors.New("the session's secrets document is invalid")
		}
		if len(secret.Lines) == 0 || len(secret.Lines) > 64 {
			return nil, fmt.Errorf("job secret %s needs 1..64 request lines", secret.Name)
		}
		run := nativeRunSecret{name: secret.Name, decoy: secret.Decoy, value: secret.Value}
		for _, text := range secret.Lines {
			line, err := egress.ParseRequestLine(text)
			if err != nil || line.String() != text {
				return nil, fmt.Errorf("job secret %s has an invalid request line", secret.Name)
			}
			run.lines = append(run.lines, line)
		}
		out = append(out, run)
	}
	return out, nil
}

// controllerRunSecrets reads this run's controller secrets, when its session has any.
func controllerRunSecrets() ([]nativeRunSecret, error) {
	path := os.Getenv(ControllerSecretsEnv)
	if path == "" {
		return nil, nil
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("read the session's secrets: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("the session's secrets file must be a private regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSecretStoreBytes+1))
	if err != nil || len(data) > maxSecretStoreBytes {
		return nil, errors.New("the session's secrets file is unreadable or too large")
	}
	defer clear(data)
	var document ControllerSecrets
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&document) != nil || document.JobDigest != os.Getenv(ControllerJobEnv) {
		return nil, errors.New("the session's secrets belong to another job")
	}
	return document.runSecrets()
}
