package box

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
	coopruntime "github.com/AndrewDryga/coop/internal/runtime"
)

type gateClient struct {
	net.Conn
	stop func()
}

func requestGate(t *testing.T, ctx context.Context, g *projectGate, want byte) gateClient {
	t.Helper()
	host, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer host.Close()
		g.serve(ctx, host)
	}()
	stop := sync.OnceFunc(func() {
		client.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("gate failed to retire on EOF")
		}
	})
	t.Cleanup(stop)
	c := gateClient{client, stop}
	c.expect(t, want)
	return c
}

func (c gateClient) expect(t *testing.T, want byte) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var reply [1]byte
	if _, err := io.ReadFull(c, reply[:]); err != nil || reply[0] != want {
		t.Fatalf("slot response %q, want %c: %v", reply, want, err)
	}
}

func TestProjectGatePrefersWaitingSiblings(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "coop-cache-example")
	a, b, c := newProjectGate(cache), newProjectGate(cache), newProjectGate(cache)
	ctx := t.Context()
	first := requestGate(t, ctx, a, 'G')
	second := requestGate(t, ctx, a, 'G')
	third := requestGate(t, ctx, a, 'W')
	// Even a burst of requests only reserves one place in the queue.
	requestGate(t, ctx, a, 'B').stop()
	sibling := requestGate(t, ctx, b, 'W')
	last := requestGate(t, ctx, c, 'W')
	first.stop()
	sibling.expect(t, 'G')
	sibling.stop()
	last.expect(t, 'G')
	second.stop()
	third.expect(t, 'G')
}

func TestProjectGateCancelsQueuedAndRunningLeases(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "coop-cache-example")
	a, b := newProjectGate(cache), newProjectGate(cache)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	requestGate(t, ctx, a, 'G')
	requestGate(t, ctx, a, 'G')
	requestGate(t, t.Context(), b, 'W').stop()
	waiter := requestGate(t, t.Context(), b, 'W')
	cancel()
	waiter.expect(t, 'G')
	requestGate(t, t.Context(), b, 'G')
}

func TestProjectGateScratchBudget(t *testing.T) {
	root := t.TempDir()
	gate := func(pool, daemon, limit string) *projectGate {
		g := newProjectGate(filepath.Join(root, pool))
		g.planScratch(t.Context(), gateTmpfsBytes(limit, 12<<30), func(context.Context) coopruntime.Machine {
			return coopruntime.Machine{ID: daemon, Memory: 12 << 30}
		})
		return g
	}
	// Nine GiB can fund two default 4 GiB mounts, or one 6 GiB mount.
	// A disk grant still owns a regular project slot.
	a := gate("a", "one", "")
	first := requestGate(t, t.Context(), a, 'G')
	second := requestGate(t, t.Context(), gate("b", "one", ""), 'G')
	disk := requestGate(t, t.Context(), a, 'D')
	waiter := requestGate(t, t.Context(), gate("a", "one", ""), 'W')
	requestGate(t, t.Context(), gate("b", "two", ""), 'G')
	disk.stop()
	waiter.expect(t, 'D')
	first.stop()
	large := gate("large", "one", "24g")
	requestGate(t, t.Context(), large, 'D').stop()
	second.stop()
	requestGate(t, t.Context(), large, 'G')
	requestGate(t, t.Context(), gate("c", "one", ""), 'D')
	requestGate(t, t.Context(), gate("c", "", ""), 'D')
	requestGate(t, t.Context(), gate("small", "two", "8g"), 'G')
}

func TestProjectGateAutomaticMountBudget(t *testing.T) {
	root := t.TempDir()
	for _, test := range []struct {
		vm, want int64
		direct   bool
		grant    byte
	}{
		{0, 4 << 30, false, 'D'}, {1 << 30, 1 << 20, false, 'D'},
		{3 << 30, 1280 << 20, false, 'D'}, {4 << 30, 2 << 30, true, 'D'},
		{4 << 30, 2 << 30, false, 'G'}, {12 << 30, 4 << 30, true, 'G'},
	} {
		g := newProjectGate(root)
		g.directGate = test.direct
		g.planScratch(t.Context(), gateTmpfsBytes("", test.vm), func(context.Context) coopruntime.Machine {
			return coopruntime.Machine{ID: "small", Memory: test.vm}
		})
		if g.scratchBytes != test.want || gateTmpfsBytes("8g", test.vm) != 2<<30 {
			t.Fatalf("daemon %d: scratch %d, want %d with explicit tuning unchanged", test.vm, g.scratchBytes, test.want)
		}
		if shm := sharedMemoryBytes("", test.vm); test.vm > 0 && shm+g.scratchBytes > coopruntime.MemoryBudget(test.vm) {
			t.Fatalf("combined mounts %d + %d exceed budget on daemon %d", shm, g.scratchBytes, test.vm)
		}
		requestGate(t, t.Context(), g, test.grant).stop()
	}
}

func TestProjectGateScratchBelowLocalMinimum(t *testing.T) {
	root := t.TempDir()
	grant := func(pool, memory string, direct bool, want byte) {
		t.Helper()
		g := newProjectGate(filepath.Join(root, pool))
		g.directGate = direct
		g.planScratch(t.Context(), gateTmpfsBytes(memory, 8<<30), func(context.Context) coopruntime.Machine {
			return coopruntime.Machine{ID: "one", Memory: 8 << 30}
		})
		requestGate(t, t.Context(), g, want)
	}
	// The two usable mounts fit in the six GiB allowance together.
	// A 1 GiB mount cannot hold even the smaller local check.
	grant("local", "8g", false, 'G')
	grant("small", "4g", false, 'D')
	// A direct fork gate needs 4 GiB before it will use the mount.
	// Reserving its 3 GiB here would displace the next full check.
	grant("fork", "12g", true, 'D')
	grant("full", "16g", true, 'G')
}

func TestProjectGateConcurrentScratch(t *testing.T) {
	root := t.TempDir()
	start := make(chan struct{})
	grants := make(chan byte, 8)
	for i := range cap(grants) {
		g := newProjectGate(filepath.Join(root, strconv.Itoa(i)))
		g.planScratch(t.Context(), gateTmpfsBytes("", 8<<30), testGateMachine)
		ticket := new(gateTicket)
		t.Cleanup(ticket.close)
		go func() {
			<-start
			grants <- g.grant(t.Context(), ticket)
		}()
	}
	close(start)
	fast := 0
	for range cap(grants) {
		switch <-grants {
		case 'G':
			fast++
		case 'D':
		default:
			t.Error("gate refused instead of running with disk scratch")
		}
	}
	if fast != 1 {
		t.Fatalf("%d simultaneous memory grants, want one", fast)
	}
}

func testGateMachine(context.Context) coopruntime.Machine {
	return coopruntime.Machine{ID: "test", Memory: 8 << 30}
}

// Leave a live slot and a waiting ticket in a different controller, then
// exit with both files open. Only kernel lock release can let us proceed.
func TestProjectGateControllerExit(t *testing.T) {
	const childKey = "COOP_TEST_GATE_CACHE"
	if cache := os.Getenv(childKey); cache != "" {
		g := newProjectGate(cache)
		var active, queued gateTicket
		dir := g.base + "-queue"
		if err := g.try(t.Context(), dir, &active); err != nil || active.slot == nil {
			t.Fatalf("active: %v", err)
		}
		if err := g.try(t.Context(), dir, &queued); err != nil || queued.file == nil || queued.slot != nil {
			t.Fatalf("queued: %v", err)
		}
		g.planScratch(t.Context(), gateTmpfsBytes("", 8<<30), testGateMachine)
		if g.grant(t.Context(), &active) != 'G' {
			t.Fatal("expected memory before controller exit")
		}
		fmt.Print("ready")
		_, _ = io.Copy(io.Discard, os.Stdin)
		// Keep file descriptors live through subprocess exit.
		runtime.KeepAlive(active)
		runtime.KeepAlive(queued)
		os.Exit(0)
	}
	cache := filepath.Join(t.TempDir(), "coop-cache-example")
	g := newProjectGate(cache)
	requestGate(t, t.Context(), g, 'G')
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProjectGateControllerExit$")
	cmd.Env = append(os.Environ(), childKey+"="+cache)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var ready [5]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil || string(ready[:]) != "ready" {
		_ = in.Close()
		t.Fatalf("controller did not start: %q %v %v", ready, err, cmd.Wait())
	}
	other := newProjectGate(filepath.Join(filepath.Dir(cache), "other"))
	other.planScratch(t.Context(), gateTmpfsBytes("", 8<<30), testGateMachine)
	requestGate(t, t.Context(), other, 'D').stop()
	next := newProjectGate(cache)
	next.planScratch(t.Context(), gateTmpfsBytes("", 8<<30), testGateMachine)
	sibling := requestGate(t, t.Context(), next, 'W')
	_ = in.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	sibling.expect(t, 'G')
	sibling.stop()
	// The child can exit between the sibling's queue scan and slot lock.
	// Force a full scan after exit before checking the abandoned tickets.
	requestGate(t, t.Context(), next, 'G').stop()
	entries, err := os.ReadDir(g.base + "-queue")
	if err != nil || len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), g.launch) {
		t.Fatalf("abandoned tickets: %v %v", entries, err)
	}
}

// Exercise the mounted client with a real socket. Stream transports may
// deliver the wait and the grant together, or close before a grant arrives.
func TestAppleGateSlotQueueClient(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Apple gate client requires Node")
	}
	for _, reply := range []string{"WG", "W"} {
		t.Run(reply, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dir := t.TempDir()
			// Loopback avoids the Unix socket path length limit under t.TempDir.
			server, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			bridge := fmt.Sprintf("{host:'127.0.0.1',port:%d}", server.Addr().(*net.TCPAddr).Port)
			script := strings.Replace(appleGateScript, "'/tmp/coop-gate.sock'", bridge, 1)
			if err := os.WriteFile(filepath.Join(dir, "gate.js"), []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			go func() {
				conn, err := server.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				if _, err := io.WriteString(conn, reply); err == nil && reply == "WG" {
					_, _ = io.Copy(io.Discard, conn)
				}
			}()
			file := filepath.Join(dir, "gate.js")
			cmd := exec.CommandContext(ctx, node, file, node, file, "sh", "-c", `test "$COOP_GATE_SLOT_HELD" = 1 && touch "$1" && exit 17`, "sh", filepath.Join(dir, "ran"))
			cmd.Env = append(os.Environ(), "COOP_GATE_SLOT_HELD=")
			out, err := cmd.CombinedOutput()
			_, ran := os.Stat(filepath.Join(dir, "ran"))
			if reply == "WG" {
				if endedWith(err) != 17 || ran != nil || !strings.Contains(string(out), "Got a gate slot") {
					t.Fatalf("nested gate: %v, marker %v: %s", err, ran, out)
				}
			} else if endedWith(err) != 1 || !os.IsNotExist(ran) || !strings.Contains(string(out), "did not start") {
				t.Fatalf("interrupted wait: %v, marker %v: %s", err, ran, out)
			}
		})
	}
}

// A disk grant still launches the normal Docker wrapper. The helper used by
// Make must inherit the same scratch even when it would choose its own tmpfs.
func TestDockerGateDiskGrant(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Docker gate helper needs Node")
	}
	for _, mode := range []string{"private", "override", "allocation failure"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dir := t.TempDir()
			server, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			bridge := fmt.Sprintf("{host:'127.0.0.1',port:%d}", server.Addr().(*net.TCPAddr).Port)
			script := strings.Replace(DockerGateSlotScript(), "'/coop/tasks/gate.sock'", bridge, 1)
			if mode == "allocation failure" {
				script = strings.Replace(script, "fs.mkdtempSync(", "fs.noSuchMethod(", 1)
			}
			file := filepath.Join(dir, "gate.js")
			if err := os.WriteFile(file, []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			go func() {
				conn, err := server.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				if _, err := io.WriteString(conn, "WD"); err == nil {
					_, _ = io.Copy(io.Discard, conn)
				}
			}()
			tmp := ""
			if mode == "override" {
				tmp = dir
			}
			cmd := exec.CommandContext(ctx, node, file, "sh", "-ec", `test -d "$TMPDIR"; test "$GOTMPDIR" = "$HOME"; echo "$TMPDIR" > "$HOME/path"; exit 17`)
			cmd.Env = append(os.Environ(), "HOME="+dir, "COOP_GATE_SLOT_HELD=", "COOP_BOX=1", "COOP_GATE_TOOL_TMP=1", "TMPDIR="+tmp, "GOTMPDIR="+dir)
			out, err := cmd.CombinedOutput()
			if endedWith(err) != 17 || !strings.Contains(string(out), "Got a gate slot") {
				t.Fatalf("disk grant: %v: %s", err, out)
			}
			data, err := os.ReadFile(filepath.Join(dir, "path"))
			if err != nil {
				t.Fatal(err)
			}
			path := strings.TrimSpace(string(data))
			switch mode {
			case "private":
				if _, err := os.Stat(path); !strings.HasPrefix(path, "/tmp/coop-gate-run.") || !os.IsNotExist(err) {
					t.Fatalf("disk scratch %q after exit: %v", path, err)
				}
			case "override":
				if path != dir {
					t.Fatalf("TMPDIR was replaced by %q", path)
				}
			case "allocation failure":
				if path != "/tmp" || !strings.Contains(string(out), "cannot create private scratch") {
					t.Fatalf("disk fallback %q: %s", path, out)
				}
			}
		})
	}
}

func TestNativeScratchUsesNamespaceOwner(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	for _, tc := range []struct {
		memory   string
		vm, size int64
		want     byte
	}{
		{"", 1 << 30, 1 << 20, 'D'},
		{"", 4 << 30, 2 << 30, 'G'},
		{"8g", 12 << 30, 2 << 30, 'G'},
		{"", 0, 4 << 30, 'D'},
	} {
		g := newProjectGate(root)
		g.planScratch(ctx, 4<<30, func(context.Context) coopruntime.Machine {
			t.Error("probed the ambient daemon after binding")
			return coopruntime.Machine{}
		})
		s := RunSpec{gateTmpfs: gateTmpfs(tc.memory)}
		m := coopruntime.Machine{ID: "owner", Memory: tc.vm}
		s.bindDockerLimits(ctx, &config.Config{Memory: tc.memory}, project.Box{}, g, m)
		if s.gateTmpfs != gateTmpfsOption(tc.size) || g.scratchBytes != tc.size || g.machine() != m {
			t.Fatalf("mount %s and lease %d on %+v differ from plan", s.gateTmpfs, g.scratchBytes, g.machine())
		}
		requestGate(t, ctx, g, tc.want).stop()
	}
	var noHelper RunSpec
	noHelper.bindDockerLimits(ctx, &config.Config{}, project.Box{}, nil, coopruntime.Machine{Memory: 1 << 30})
	if noHelper.gateTmpfs != "" {
		t.Fatal("added an unrequested mount")
	}
}

func TestNativeLimitsFitTheOwnerBeforeMounts(t *testing.T) {
	s := RunSpec{Quiet: true, gateTmpfs: gateTmpfs("16g")}
	asked := &config.Config{Memory: "16g", CPUs: "8"}
	cfg := s.bindDockerLimits(t.Context(), asked, project.Box{Memory: "16g", CPUs: "8"}, nil, coopruntime.Machine{Memory: 4 << 30, CPUs: 2})
	if cfg.Memory != "3221225472" || cfg.CPUs != "1.5" || s.gateTmpfs != gateTmpfsOption(768<<20) ||
		sharedMemoryBytes(cfg.Memory, 4<<30) != 768<<20 || asked.Memory != "16g" {
		t.Fatalf("bound limits: %s %s %s", cfg.Memory, cfg.CPUs, s.gateTmpfs)
	}
}

func TestNativeLimitsRestoreTheRequestWhenOwnerHasRoom(t *testing.T) {
	ctx := t.Context()
	s := RunSpec{Quiet: true, gateTmpfs: gateTmpfs("8g")}
	b := project.Box{Memory: "8g", CPUs: "4"}
	g := newProjectGate(t.TempDir())
	first := s.bindDockerLimits(ctx, &config.Config{Memory: b.Memory, CPUs: b.CPUs}, b, g,
		coopruntime.Machine{ID: "initial", Memory: 4 << 30, CPUs: 2})
	if first.Memory != "3221225472" || first.CPUs != "1.5" {
		t.Fatal("first machine did not reduce both limits")
	}
	owner := coopruntime.Machine{ID: "owner", Memory: 12 << 30, CPUs: 8}
	for _, partial := range []coopruntime.Machine{{CPUs: owner.CPUs}, {Memory: owner.Memory}} {
		cfg := s.bindDockerLimits(ctx, first, b, g, partial)
		if partial.Memory == 0 && (cfg.Memory != first.Memory || cfg.CPUs != b.CPUs) ||
			partial.CPUs == 0 && (cfg.CPUs != first.CPUs || cfg.Memory != b.Memory) {
			t.Fatalf("partial machine %+v: %s, %s", partial, cfg.Memory, cfg.CPUs)
		}
	}
	final := s.bindDockerLimits(ctx, first, b, g, owner)
	if final.Memory != b.Memory || final.CPUs != b.CPUs || s.gateTmpfs != gateTmpfsOption(2<<30) ||
		sharedMemoryBytes(final.Memory, owner.Memory) != 2<<30 || g.scratchBytes != 2<<30 || g.machine() != owner {
		t.Fatalf("bound limits %s %s, mount %s, lease %d on %+v", final.Memory, final.CPUs, s.gateTmpfs, g.scratchBytes, g.machine())
	}
	requestGate(t, ctx, g, 'G').stop()
	first.SetRuntimeLimits("1", "2g", "20")
	limited := s.bindDockerLimits(ctx, first, b, g, owner)
	if limited.Memory != "2g" || limited.CPUs != "1" || g.scratchBytes != gateTmpfsBytes("2g", owner.Memory) {
		t.Fatal("owner replaced a controller grant")
	}
}

func TestReplaceDockerLimits(t *testing.T) {
	cfg := &config.Config{NoNewPrivileges: true, Pids: "128"}
	rt := coopruntime.Runtime{Name: "docker"}
	optionsFor := func(total int64) []string {
		return appendGateTmpfs(boxLimits(cfg, rt, total), gateTmpfsOption(gateTmpfsBytes("", total)))
	}
	before, after := optionsFor(12<<30), optionsFor(1<<30)
	options := append([]string{"--init", "-e", "TERM"}, before...)
	options = append(options, "--shm-size", "256m")
	if err := replaceDockerLimits(options, before, after); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(options[3:len(options)-2], after) || !slices.Equal(options[len(options)-2:], []string{"--shm-size", "256m"}) {
		t.Fatalf("unexpected refit %q", options)
	}
	for i, value := range map[int]string{0: "--other", 1: "other", len(after) - 1: "/other:rw,size=1m"} {
		bad := slices.Clone(after)
		bad[i] = value
		opts := slices.Clone(before)
		if err := replaceDockerLimits(opts, before, bad); err == nil || !slices.Equal(opts, before) {
			t.Fatalf("accepted or partly applied change %d", i)
		}
	}
	if err := replaceDockerLimits(options, before, after); err == nil {
		t.Fatal("replaced unexpected limits")
	}
}
