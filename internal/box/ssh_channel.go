package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// SSHAgentServer serves one box agent connection until it closes. internal/sshagent's Proxy is the
// one launches use; box only carries it, as it carries TaskToolServer.
type SSHAgentServer interface {
	Serve(ctx context.Context, conn io.ReadWriteCloser) error
}

// LabelSSHChannel is the LabelKey value on the SSH agent channel's helper container and volume.
const LabelSSHChannel = "ssh-channel"

const sshChannelVolumePrefix = "coop-ssh-"

// NewSSHChannelVolume names a run-private SSH channel volume; the same name names its helper.
func NewSSHChannelVolume() string { return sshChannelVolumePrefix + randid.Hex(8) }

func validSSHChannelVolume(name string) bool {
	nonce, ok := strings.CutPrefix(name, sshChannelVolumePrefix)
	return ok && len(nonce) == 16 && strings.Trim(nonce, "0123456789abcdef") == ""
}

// sshChannelMount is the box-side bind: the channel volume, read-only, at the socket's directory.
// The box can connect to the socket but never replace it.
func sshChannelMount(volume string) string {
	return volume + ":" + networkgateway.SSHAgentSocketDir + ":ro"
}

// startSSHChannel gives a run its SSH agent socket. The task channel's transport (see
// helperChannel), with two differences: the helper runs coop-net's binary-safe relay from the
// gateway image (image), not node from the box's image, and every runtime restriction applies,
// since a socket the box uses to reach the person's SSH agent is worth more than task tools.
//
// The volume is new for this run and only the run's own box mounts it, so nothing else can reach
// the socket. Each connection the box makes is served by server on the host; the helper only
// carries bytes. When the run ends, or its coop dies, the helper sees EOF and exits, which removes
// the socket; close then removes the volume, and ReapOrphanChannels takes a killed run's.
func startSSHChannel(ctx context.Context, rt runtime.Runtime, image, volume, runID, owner string, server SSHAgentServer) (*helperChannel, error) {
	if !rt.SupportsRunLimits() {
		return nil, errors.New("SSH channel: SSH access needs Docker")
	}
	if !validSSHChannelVolume(volume) || server == nil || image == "" {
		return nil, fmt.Errorf("SSH channel: invalid channel %q", volume)
	}
	args := []string{"run", "--rm", "-i", "--network", "none", "--user", "0:0",
		"--name", volume, "--label", LabelKey + "=" + LabelSSHChannel}
	if runID != "" {
		args = append(args, "--label", LabelRun+"="+runID)
	}
	// Root inside its own namespace only to make the socket in the fresh volume, which root owns.
	// GOMAXPROCS keeps the Go runtime's threads well under the pid limit on a many-core host.
	args = append(args, "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--memory", "32m", "--pids-limit", "16", "-e", "GOMAXPROCS=2",
		"-v", volume+":"+networkgateway.SSHAgentSocketDir,
		"--entrypoint", "/usr/local/bin/coop-net", image, "ssh-agent-relay", networkgateway.SSHAgentSocketPath)
	return startHelperChannel(ctx, rt, "SSH channel", volume, channelVolumeLabels(LabelSSHChannel, runID, owner), args,
		func(ctx context.Context, helper *runtime.Helper, ready func()) error {
			return networkgateway.ServeSSHAgentRelay(ctx, helper.Stdout, helper.Stdin, ready, func(ctx context.Context, conn io.ReadWriteCloser) {
				_ = server.Serve(ctx, conn)
			})
		})
}
