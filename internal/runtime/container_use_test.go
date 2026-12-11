package runtime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// One listing keeps only the containers that carry one of the keys, with their published ports;
// one stats call reads each container's CPU and memory.
func TestRunningContainersLabeledAndTheirUse(t *testing.T) {
	script := filepath.Join(t.TempDir(), "docker")
	body := "#!/bin/sh\ncase \"$1\" in\n" +
		"ps) printf '%s\\n' '[\"aaa\",\"coop-box\",\"0.0.0.0:8080->80/tcp, 9000/tcp\",\"box\",\"\"]' '[\"bbb\",\"guard\",\"\",\"\",\"net-1\"]' '[\"ccc\",\"postgres\",\"\",\"\",\"\"]' ;;\n" +
		"stats) printf '%s\\n' '[\"aaa\",\"1.50%\",\"71.2MiB / 23.5GiB\"]' '[\"bbb\",\"--\",\"0B / 0B\"]' ;;\n" +
		"esac\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := Runtime{Name: script}
	listed, err := rt.RunningContainersLabeled(context.Background(), []string{"coop", "coop.network.run"}, "coop", "coop.network.run")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].ID != "aaa" || listed[0].Name != "coop-box" || listed[1].Labels["coop.network.run"] != "net-1" {
		t.Fatalf("listed = %+v", listed)
	}
	if want := []string{"0.0.0.0:8080->80/tcp"}; !slices.Equal(listed[0].Ports, want) {
		t.Errorf("ports = %v, want %v", listed[0].Ports, want)
	}
	use, err := rt.ContainersUse(context.Background(), []string{"aaa", "bbb"})
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := use["aaa"]; !ok || u.CPUPercent != 1.5 || u.MemoryBytes != 74658611 {
		t.Errorf("use of aaa = %+v", use["aaa"])
	}
	if _, ok := use["bbb"]; ok {
		t.Error("a container with no CPU figure has use")
	}
}

func TestParseByteSize(t *testing.T) {
	for text, want := range map[string]int64{"0B": 0, "512kB": 512000, "1.5GiB": 3 << 29, " 2MB ": 2000000} {
		if got, ok := parseByteSize(text); !ok || got != want {
			t.Errorf("parseByteSize(%q) = %d, %v; want %d", text, got, ok, want)
		}
	}
	if _, ok := parseByteSize("lots"); ok {
		t.Error("a size with no unit parsed")
	}
}
