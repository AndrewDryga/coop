package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
)

// FreezeCompose records the local daemon selected for one service operation.
// Every subsequent Compose command rechecks that exact daemon, even if the
// operator changes Docker contexts while a terminal approval is open.
func (r Runtime) FreezeCompose(ctx context.Context) (Runtime, error) {
	if r.AppleReady() {
		if r.composeDaemon != "" {
			if err := r.checkAppleBinding(ctx); err != nil {
				return Runtime{}, err
			}
			return r, nil
		}
		id, _, err := r.AppleIdentity(ctx)
		r.composeDaemon = id
		return r, err
	}
	if r.kind() != runtimeDocker {
		// Scripted process suites have no daemon. Bind each fixture to
		// its own executable. Releases never accept these runtimes.
		if fakeRuntimes && r.kind() == runtimeUnknown && r.Name != "" {
			r.composeDaemon = "scripted:" + r.Name
		}
		return r, nil
	}
	docker, err := InspectDocker(ctx, r)
	if err != nil {
		return Runtime{}, err
	}
	defer docker.Close()
	r.composeEndpoint, r.composeDaemon, r.composeVersion = docker.Endpoint(), docker.Info().ID, docker.Info().ServerVersion
	return r, nil
}

// ComposeEngineVersion is the engine version of the daemon FreezeCompose froze, or "" when nothing is
// frozen (a runtime other than Docker).
func (r Runtime) ComposeEngineVersion() string { return r.composeVersion }

func (r Runtime) ComposeBinding() (endpoint, daemonID string) {
	return r.composeEndpoint, r.composeDaemon
}

// Preserve unbound CLI diagnostics (including removal already in progress).
func (r Runtime) serviceRemovalOutput(ctx context.Context, args ...string) ([]byte, error) {
	if r.composeEndpoint == "" {
		return contextCommand(ctx, r.Name, args...).CombinedOutput()
	}
	return r.serviceOutput(ctx, args...)
}

// Service cleanup must not follow an ambient context changed after Compose ran.
func (r Runtime) serviceOutput(ctx context.Context, args ...string) ([]byte, error) {
	if r.composeEndpoint == "" {
		return contextCommand(ctx, r.Name, args...).Output()
	}
	docker, err := bindDocker(ctx, r, r.composeEndpoint, r.composeDaemon, false)
	if err != nil {
		return nil, err
	}
	defer docker.Close()
	return docker.output(ctx, 1<<20, args...)
}

// ComposeImageID inspects an image on the daemon frozen for this service operation.
// It never pulls; callers decide explicitly whether a terminal review may do so.
func (r Runtime) ComposeImageID(ctx context.Context, image string) (string, error) {
	if r.AppleReady() && r.composeDaemon != "" {
		if err := r.checkAppleBinding(ctx); err != nil {
			return "", err
		}
		id := r.ImageIDContext(ctx, image)
		if id == "" {
			return "", errors.New("service image unavailable")
		}
		return id, nil
	}
	if r.composeEndpoint == "" || r.composeDaemon == "" {
		return "", errors.New("Docker daemon must be frozen before inspecting a service image")
	}
	docker, err := bindDocker(ctx, r, r.composeEndpoint, r.composeDaemon, false)
	if err != nil {
		return "", err
	}
	defer docker.Close()
	id, _, err := docker.Image(ctx, image)
	return id, err
}

// ServiceImageRefused is a service image PullComposeImage never asked a registry for: the reference
// cannot name an image, or the runtime is not the one this operation froze. The same operation can
// never download it, unlike a registry or a runtime that did not answer.
type ServiceImageRefused struct{ Err error }

func (e *ServiceImageRefused) Error() string { return e.Err.Error() }
func (e *ServiceImageRefused) Unwrap() error { return e.Err }

// PullComposeImage fetches a service image a review or a start names that the
// daemon lacks. The reference is an argument, never a Docker option or shell
// fragment. It returns a *ServiceImageRefused before any download.
func (r Runtime) PullComposeImage(ctx context.Context, image string) error {
	if r.AppleReady() && r.composeDaemon != "" && dockerToken(image, 512) && !strings.HasPrefix(image, "-") {
		if err := r.checkAppleBinding(ctx); err != nil {
			if errors.Is(err, errAppleChanged) {
				return &ServiceImageRefused{Err: err}
			}
			return err
		}
		code, err := r.RunInterruptible(ctx, nil, io.Discard, io.Discard, "image", "pull", image)
		if code != 0 || err != nil {
			return errors.Join(errors.New("pull Apple service image"), err)
		}
		return nil
	}
	if r.composeEndpoint == "" || r.composeDaemon == "" || !dockerToken(image, 512) || strings.HasPrefix(image, "-") {
		return &ServiceImageRefused{Err: errors.New("invalid service image reference or unfrozen Docker daemon")}
	}
	var stderr bytes.Buffer
	code, err := r.RunComposeContext(ctx, nil, io.Discard, &stderr, "pull", image)
	if err != nil {
		return err
	}
	if code != 0 {
		// Docker prints its progress on stdout and the reason, such as a denied login, last on stderr.
		reason := strings.TrimSpace(stderr.String())
		if reason = strings.TrimSpace(reason[strings.LastIndexByte(reason, '\n')+1:]); reason != "" {
			return fmt.Errorf("Docker image pull failed: %s", reason)
		}
		return errors.New("Docker image pull failed")
	}
	return nil
}

// RunComposeContext uses a private Docker config containing registry authentication
// but never the host's proxy injection rules. It pins a frozen operation to its
// inspected local daemon. Other runtime dialects retain their existing runner.
func (r Runtime) RunComposeContext(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (int, error) {
	if r.kind() != runtimeDocker {
		return r.RunInterruptible(ctx, stdin, stdout, stderr, args...)
	}
	bindCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var docker *Docker
	var err error
	if r.composeEndpoint == "" {
		docker, err = InspectDocker(bindCtx, r)
	} else {
		docker, err = bindDocker(bindCtx, r, r.composeEndpoint, r.composeDaemon, false)
	}
	if err != nil {
		return -1, err
	}
	defer docker.Close()
	return docker.runCompose(ctx, stdin, stdout, stderr, args...)
}

// Execute through the bound client: the caller supplies Compose arguments, never
// an executable. Keep registry configuration private for this operation.
func (docker *Docker) runCompose(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (int, error) {
	config, cleanup, err := privateComposeClientConfig()
	if err != nil {
		return -1, err
	}
	defer cleanup()
	authEnv, err := composeAuthEnvironment()
	if err != nil {
		return -1, err
	}
	argv := append([]string{"--config", config, "--host", docker.Endpoint()}, args...)
	cmd := contextCommand(ctx, docker.Binary(), argv...)
	cmd.Env = docker.env
	if authEnv != "" {
		cmd.Env = append(cmd.Env, authEnv)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	code, err := exitCode(docker.Binary(), cmd.Run())
	return code, errors.Join(err, ctx.Err())
}

// Docker's environment-only registry auth takes precedence over config.json and credential
// helpers. Keep that exact CLI behavior for Compose, but accept only bounded auth data and never
// pass other DOCKER_* settings or proxy configuration into the service operation.
func composeAuthEnvironment() (string, error) {
	value := os.Getenv("DOCKER_AUTH_CONFIG")
	if value == "" {
		return "", nil
	}
	if len(value) > 1<<20 {
		return "", errors.New("docker registry auth environment exceeds 1 MiB")
	}
	var config struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return "", errors.New("docker registry auth environment is invalid")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return "", errors.New("docker registry auth environment has extra data")
	}
	for registry, auth := range config.Auths {
		decoded, err := base64.StdEncoding.DecodeString(auth.Auth)
		if registry == "" || err != nil || !strings.Contains(string(decoded), ":") {
			return "", errors.New("docker registry auth environment has an invalid entry")
		}
	}
	return "DOCKER_AUTH_CONFIG=" + value, nil
}

func privateComposeClientConfig() (string, func(), error) {
	parent, err := config.PrivateRunfiles(nil)
	if err != nil {
		return "", nil, err
	}
	root, err := os.MkdirTemp(parent, "coop-compose-client-")
	if err != nil {
		return "", nil, err
	}
	var created []string
	cleanup := func() {
		for i := len(created) - 1; i >= 0; i-- {
			_ = os.Remove(created[i])
		}
		_ = os.Remove(root)
	}
	original := os.Getenv("DOCKER_CONFIG")
	if original == "" {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			cleanup()
			return "", nil, homeErr
		}
		original = filepath.Join(home, ".docker")
	}
	data, err := os.ReadFile(filepath.Join(original, "config.json"))
	if err == nil {
		if len(data) > 1<<20 {
			cleanup()
			return "", nil, errors.New("Docker client config exceeds 1 MiB")
		}
		var source map[string]json.RawMessage
		if err := json.Unmarshal(data, &source); err != nil {
			cleanup()
			return "", nil, errors.New("Docker client config is invalid")
		}
		selected := map[string]json.RawMessage{}
		for _, key := range []string{"auths", "credsStore", "credHelpers"} {
			if value, ok := source[key]; ok {
				selected[key] = value
			}
		}
		filtered, err := json.Marshal(selected)
		if err != nil {
			cleanup()
			return "", nil, err
		}
		path := filepath.Join(root, "config.json")
		if err := os.WriteFile(path, filtered, 0o600); err != nil {
			cleanup()
			return "", nil, err
		}
		created = append(created, path)
	} else if !errors.Is(err, os.ErrNotExist) {
		cleanup()
		return "", nil, err
	}
	plugins := filepath.Join(original, "cli-plugins")
	if info, err := os.Stat(plugins); err == nil && info.IsDir() {
		link := filepath.Join(root, "cli-plugins")
		if err := os.Symlink(plugins, link); err != nil {
			cleanup()
			return "", nil, err
		}
		created = append(created, link)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		cleanup()
		return "", nil, err
	}
	return root, cleanup, nil
}

// ComposeProjectContainerIDs includes stopped containers and orphans. A
// candidate stack can skip up only if it accounts for this complete set.
func (r Runtime) ComposeProjectContainerIDs(ctx context.Context, project string) ([]string, error) {
	if !r.IsDocker() || r.composeEndpoint == "" || r.composeDaemon == "" || !dockerToken(project, 256) {
		return nil, errors.New("invalid service project or unfrozen Docker daemon")
	}
	docker, err := bindDocker(ctx, r, r.composeEndpoint, r.composeDaemon, false)
	if err != nil {
		return nil, err
	}
	defer docker.Close()
	return docker.boundContainerIDs(ctx, "label=com.docker.compose.project="+project)
}
