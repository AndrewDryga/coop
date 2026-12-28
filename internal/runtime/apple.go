package runtime

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	// A release without this command or its JSON output refuses it. Starting that one, or one that
	// already runs, would not help.
	if err != nil && !parsed && probe.Err() == nil {
		r.appleRefusal = commandOutputError(err, nil).Error()
	}
	return r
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
