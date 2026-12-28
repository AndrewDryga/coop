package networkgateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

const pinnedEnvoyImage = "envoyproxy/envoy:v1.40.2@sha256:8de97e654644827d62afdbf7e1d3dc9fee01a8690d410dd1c63a30dc6b6cecbb"

func TestEnvoyLogFormatProducesRealNewlineFraming(t *testing.T) {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(EnvoyBootstrap), &root); err != nil {
		t.Fatal(err)
	}
	found := 0
	var visit func(*yaml.Node)
	visit = func(node *yaml.Node) {
		if node.Kind == yaml.MappingNode {
			for i := 0; i < len(node.Content); i += 2 {
				if node.Content[i].Value == "inline_string" {
					found++
					value := node.Content[i+1].Value
					if !strings.HasSuffix(value, "\n") || strings.Count(value, "\n") != 1 || strings.Contains(value, `\n`) {
						t.Error("Envoy events lack actual newline framing after YAML decoding")
					}
				}
			}
		}
		for _, child := range node.Content {
			visit(child)
		}
	}
	visit(&root)
	if found != 1 {
		t.Fatalf("wanted exactly one bounded log format, got %d", found)
	}
}

// The idle limit is an hour and an HTTP/1 request has no ping, so only the kernel's own probes find
// a path that died under one.
func TestEnvoyProbesAQuietUpstreamConnection(t *testing.T) {
	var bootstrap struct {
		Static struct {
			Clusters []struct {
				Name    string `yaml:"name"`
				Options struct {
					Keepalive struct {
						Probes   int `yaml:"keepalive_probes"`
						Time     int `yaml:"keepalive_time"`
						Interval int `yaml:"keepalive_interval"`
					} `yaml:"tcp_keepalive"`
				} `yaml:"upstream_connection_options"`
			} `yaml:"clusters"`
		} `yaml:"static_resources"`
	}
	if err := yaml.Unmarshal([]byte(EnvoyBootstrap), &bootstrap); err != nil {
		t.Fatal(err)
	}
	if len(bootstrap.Static.Clusters) != 1 {
		t.Fatalf("clusters = %+v, want the one every flow uses", bootstrap.Static.Clusters)
	}
	probe := bootstrap.Static.Clusters[0].Options.Keepalive
	dead := time.Duration(probe.Time+probe.Probes*probe.Interval) * time.Second
	// Each of the three left out would take the kernel's default: two hours before the first probe.
	if probe.Time <= 0 || probe.Probes <= 0 || probe.Interval <= 0 || dead > 10*time.Minute {
		t.Errorf("a dead connection is found after %v with %+v, want a set time of at most 10m", dead, probe)
	}
}

func TestPinnedEnvoyValidatesBootstrap(t *testing.T) {
	if os.Getenv("COOP_EGRESS_LIVE_TESTS") != "1" {
		t.Skip("opt-in pinned Docker gateway qualification")
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait.Deadline)
	defer cancel()
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(random[:])
	name := "coop-network-check-" + id
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait.Deadline)
		defer cancel()
		label, err := exec.CommandContext(ctx, "docker", "container", "inspect", "--format", `{{index .Config.Labels "coop.network.fixture"}}`, name).CombinedOutput()
		if err != nil {
			if !strings.Contains(string(label), "No such container") && !strings.Contains(string(label), "No such object") {
				t.Errorf("fixture cleanup could not verify ownership: %v %s", err, label)
			}
			return
		}
		if strings.TrimSpace(string(label)) != id {
			t.Error("fixture cleanup refused mismatched ownership")
			return
		}
		if output, err := exec.CommandContext(ctx, "docker", "rm", "-f", name).CombinedOutput(); err != nil {
			t.Errorf("exact-owned fixture cleanup: %v %s", err, output)
		}
	})
	// No credentials, repository, networking, privileges or host filesystem are
	// exposed. This validates fields in the actual pinned binary, not a mock.
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--name", name, "--label", "coop.network.fixture="+id, "--network", "none", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--read-only", "--user", "65532:65532", "--memory", "256m", "--pids-limit", "32",
		"--tmpfs", "/private:rw,nosuid,nodev,noexec,uid=65532,gid=65532,mode=0700,size=1m",
		"--entrypoint", "envoy", pinnedEnvoyImage, "--mode", "validate", "--disable-hot-restart", "--concurrency", "1",
		"--file-flush-interval-msec", "100", "--file-flush-min-size-kb", "1", "--config-yaml", EnvoyBootstrap)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pinned Envoy bootstrap validation: %v\n%s", err, output)
	}
	t.Logf("pinned Envoy bootstrap validated: %s", pinnedEnvoyImage)
}
