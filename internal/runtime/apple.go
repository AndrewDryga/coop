package runtime

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"time"
)

// A container executable on PATH does not prove that its API service is
// running or supports the socket and network controls this host needs.
func detectApple(ctx context.Context, name string) Runtime {
	r := Runtime{Name: name}
	if !r.IsApple() || runtime.GOOS != "darwin" {
		return r
	}
	probe, cancel := context.WithTimeout(ctx, daemonProbeTimeout)
	defer cancel()
	data, err := contextCommand(probe, name, "system", "status", "--format", "json").Output()
	// A stopped service returns valid JSON and exits with status 1.
	var state struct{ Status string }
	parsed := json.Unmarshal(data, &state) == nil
	r.appleStopped = err != nil || !parsed || state.Status != "running"
	r.appleReady = err == nil && appleSupported(data)
	if !r.appleStopped && !r.appleReady {
		r.appleUnsupported = appleShortfall(data)
	}
	// A release without this command or its JSON output refuses it. Starting that one, or one that
	// already runs, would not help.
	if err != nil && !parsed && probe.Err() == nil {
		r.appleRefusal = commandOutputError(err, nil).Error()
	}
	return r
}

// ErrAppleUnsupported is a running Apple Container co:op does not support. An open box may still work
// on it, so only what needs a supported one fails, with this error.
var ErrAppleUnsupported = errors.New("co:op does not support the running Apple Container")

// AppleUnsupported says why the running Apple Container cannot serve a launch that needs a supported
// one, and what to install. It is nil for one that can, one that is not running, and for Docker.
func (r Runtime) AppleUnsupported() error {
	if r.appleUnsupported == "" {
		return nil
	}
	return fmt.Errorf("%w %s", ErrAppleUnsupported, r.appleUnsupported)
}

var appleRelease = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,39}$`)

// appleShortfall explains the status appleSupported refused.
func appleShortfall(data []byte) string {
	var status struct {
		Client, Server struct{ Version string }
		Host           struct{ Architecture string }
	}
	_ = json.Unmarshal(data, &status)
	if arch := status.Host.Architecture; arch != "arm64" && appleRelease.MatchString(arch) {
		return "— it needs a Mac with Apple silicon, and this one is " + arch
	}
	release := func(version string) string {
		if !appleRelease.MatchString(version) {
			return "unknown"
		}
		return version
	}
	return fmt.Sprintf("(client %s, system %s) — install a 1.x release from 1.7.1, run 'container system stop' and 'container system start', and retry",
		release(status.Client.Version), release(status.Server.Version))
}

func appleSupported(data []byte) bool {
	var status struct {
		Status         string
		Client, Server struct{ Version string }
		Host           struct{ Architecture string }
	}
	if json.Unmarshal(data, &status) != nil || status.Status != "running" || status.Host.Architecture != "arm64" {
		return false
	}
	for _, version := range []string{status.Client.Version, status.Server.Version} {
		var major, minor, patch int
		if _, err := fmt.Sscanf(version, "%d.%d.%d", &major, &minor, &patch); err != nil ||
			fmt.Sprintf("%d.%d.%d", major, minor, patch) != version ||
			major != 1 || minor < 7 || patch < 0 || minor == 7 && patch < 1 {
			return false
		}
	}
	return true
}

func (r Runtime) appleImageID(parent context.Context, image string) string {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	data, err := contextCommand(ctx, r.Name, "image", "inspect", image).Output()
	var rows []struct{ ID string }
	if err != nil || json.Unmarshal(data, &rows) != nil || len(rows) != 1 || len(rows[0].ID) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(rows[0].ID); err != nil {
		return ""
	}
	return "sha256:" + rows[0].ID
}

func appleLabels(c Container, names []string) map[string]string {
	labels := make(map[string]string, len(names))
	for _, name := range names {
		labels[name] = c.Labels[name]
	}
	return labels
}
