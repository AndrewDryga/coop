package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
)

// One listing keeps only the containers that carry one of the keys, with their published ports;
// one stats call reads each container's CPU and memory when Docker has no local socket to ask.
func TestRunningContainersLabeledAndTheirUse(t *testing.T) {
	// No context answers, so the socket is unknown and docker stats is asked.
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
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

// A Docker on a local socket is asked there, twice, and its figures are worked out as docker stats
// does: CPU over the window between the samples, memory without the inactive file cache. docker
// stats itself is never run. A container the daemon does not know is left out.
func TestContainersUseFromTheDockerSocket(t *testing.T) {
	var mu sync.Mutex
	reads := map[string]int{}
	endpoint := dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, prefixed := strings.CutPrefix(r.URL.Path, "/containers/")
		id, suffixed := strings.CutSuffix(id, "/stats")
		if !prefixed || !suffixed || r.URL.Query().Get("one-shot") != "true" || r.URL.Query().Get("stream") != "false" || id == "gone" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		reads[id]++
		n := uint64(reads[id])
		mu.Unlock()
		// Between the two samples the container used 0.05 s of CPU while the 4-CPU host used 1 s:
		// 5% of all of it, 20% of one core. cgroup v2 names its file cache inactive_file.
		sample := map[string]any{
			"cpu_stats":    map[string]any{"cpu_usage": map[string]any{"total_usage": 1e9 + n*5e7}, "system_cpu_usage": 1e12 + n*1e9, "online_cpus": 4},
			"memory_stats": map[string]any{"usage": 300 << 20, "stats": map[string]uint64{"inactive_file": 100 << 20}},
		}
		_ = json.NewEncoder(w).Encode(sample)
	}))
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", endpoint)
	script := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"docker $1 ran\" >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	use, err := Runtime{Name: script}.ContainersUse(context.Background(), []string{"aaa", "gone"})
	if err != nil {
		t.Fatal(err)
	}
	if want := (ContainerUse{CPUPercent: 20, MemoryBytes: 200 << 20}); use["aaa"] != want || len(use) != 1 {
		t.Errorf("use = %+v, want only aaa with %+v", use, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if reads["aaa"] != 2 {
		t.Errorf("aaa was sampled %d times, want 2", reads["aaa"])
	}
}

// A sample of many containers holds at most sampleReaders requests open at once, and still reads
// every container.
func TestSampleContainersBoundsItsRequests(t *testing.T) {
	var mu sync.Mutex
	open, most := 0, 0
	endpoint := dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		open++
		most = max(most, open)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		open--
		mu.Unlock()
		_, _ = w.Write([]byte(`{"memory_stats":{"usage":1}}`))
	}))
	ids := make([]string, 3*sampleReaders)
	for i := range ids {
		ids[i] = fmt.Sprintf("c%d", i)
	}
	samples, err := sampleContainers(context.Background(), endpoint, ids)
	if err != nil || len(samples) != len(ids) {
		t.Fatalf("sampled %d of %d containers, err %v", len(samples), len(ids), err)
	}
	mu.Lock()
	defer mu.Unlock()
	if most > sampleReaders {
		t.Errorf("%d requests were open at once, want at most %d", most, sampleReaders)
	}
}

// docker stats reads the use when the local socket does not: nothing listens there, the daemon
// there knows none of the listed containers (another daemon listed them), or it takes the request
// and never answers. The last must leave docker stats the time the caller gave, not spend it.
func TestContainersUseFallsBackWhenTheSocketDoesNotAnswer(t *testing.T) {
	saved := socketUseTimeout
	socketUseTimeout = useWindow + 300*time.Millisecond // room for a reading that answers
	t.Cleanup(func() { socketUseTimeout = saved })
	daemons := map[string]func(t *testing.T) string{
		"nothing listens": func(t *testing.T) string { return "unix://" + filepath.Join(t.TempDir(), "docker.sock") },
		"another daemon": func(t *testing.T) string {
			return dockersock.ServeHandler(t, http.NotFoundHandler())
		},
		"never answers": func(t *testing.T) string {
			return dockersock.ServeHandler(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		},
	}
	for name, daemon := range daemons {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DOCKER_CONTEXT", "")
			t.Setenv("DOCKER_HOST", daemon(t))
			script := filepath.Join(t.TempDir(), "docker")
			if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' '[\"aaa\",\"1.50%\",\"1MiB / 1GiB\"]'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			use, err := Runtime{Name: script}.ContainersUse(ctx, []string{"aaa"})
			if want := (ContainerUse{CPUPercent: 1.5, MemoryBytes: 1 << 20}); err != nil || use["aaa"] != want {
				t.Errorf("use = (%+v, %v), want aaa with %+v from docker stats", use, err, want)
			}
		})
	}
}

// Without online_cpus the CPU count is the length of the per-CPU list, and cgroup v1 names its file
// cache total_inactive_file; a window with no host time counts as no use.
func TestContainerSampleFigures(t *testing.T) {
	var before, after containerSample
	before.CPU.Usage.Total, before.CPU.System = 1000, 100000
	after.CPU.Usage.Total, after.CPU.System = 1333, 110000
	after.CPU.Usage.PerCPU = []uint64{1, 2}
	if got := cpuPercent(before, after); got != 6.66 {
		t.Errorf("cpu = %v, want 6.66", got)
	}
	if got := cpuPercent(after, after); got != 0 {
		t.Errorf("cpu over no time = %v, want 0", got)
	}
	after.Memory.Usage = 500
	after.Memory.Stats = map[string]uint64{"total_inactive_file": 200, "inactive_file": 50}
	if got := after.memoryUsed(); got != 300 {
		t.Errorf("memory under cgroup v1 = %d, want 300", got)
	}
	after.Memory.Stats = map[string]uint64{"inactive_file": 600}
	if got := after.memoryUsed(); got != 500 {
		t.Errorf("memory with more cache than usage = %d, want the usage, 500", got)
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
