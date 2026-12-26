package box

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/gatewayimage"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// openBrokerSnapshot has one server of every shape an open run meets: three Coop brokers (two on
// exact routes, one legacy SSE on its wider same-host route), two it cannot (a secret in two places,
// and a URL that is not plain https on 443), plus a local server and a remote one with no secret.
const openBrokerSnapshot = `{"mcpServers":{
	"docs":{"type":"http","url":"https://docs.example/mcp","bearer_token_env_var":"DOCS_TOKEN"},
	"tickets":{"type":"http","url":"https://tickets.example/mcp","headers":{"X-Api-Key":"key ${TICKETS_KEY}"}},
	"stream":{"type":"sse","url":"https://stream.example/sse","bearer_token_env_var":"STREAM_TOKEN"},
	"twice":{"type":"http","url":"https://twice.example/mcp","bearer_token_env_var":"TWICE_TOKEN","headers":{"X-Key":"${TWICE_KEY}"}},
	"inside":{"type":"http","url":"https://inside.example:8443/mcp","bearer_token_env_var":"INSIDE_TOKEN"},
	"public":{"type":"http","url":"https://public.example/mcp"},
	"local":{"command":"true"}}}`

const openBrokerEnv = "DOCS_TOKEN=docs-secret\nTICKETS_KEY=tickets-secret\nSTREAM_TOKEN=stream-secret\n" +
	"TWICE_TOKEN=twice-secret\nTWICE_KEY=twice-key\nINSIDE_TOKEN=inside-secret\nKEPT=kept\n"

func openBrokerFixture(t *testing.T) (*config.Config, RunSpec) {
	t.Helper()
	run := openBrokerFixtureWithEnv(t, openBrokerEnv)
	return run.cfg, run.spec
}

type openBrokerRun struct {
	cfg  *config.Config
	spec RunSpec
}

func openBrokerFixtureWithEnv(t *testing.T, env string) openBrokerRun {
	t.Helper()
	configDir := t.TempDir()
	mcpFile := filepath.Join(configDir, "mcp.json")
	writeRepoFile(t, mcpFile, openBrokerSnapshot)
	writeRepoFile(t, filepath.Join(configDir, "env"), env)
	cfg := &config.Config{ConfigDir: configDir, HomeInBox: "/home/node", MCPFile: mcpFile, MCPInBox: "/home/node/.mcp.json", Egress: "open"}
	claude, _ := agents.Get("claude")
	return openBrokerRun{cfg: cfg, spec: RunSpec{Image: "i", Repo: t.TempDir(), Cmd: claude.Interactive(cfg), Agent: "claude",
		AgentCommand: true, Homes: true, Batch: true, Quiet: true}}
}

// A helper is planned for every secret a fixed route can carry, and only its variables are kept out
// of the box. A server no route can carry keeps today's behaviour — its secret rides in, as it did
// before — and says why, so nothing changes silently.
func TestOpenRunPlansAHelperOnlyForTheSecretsItCanKeepOut(t *testing.T) {
	cfg, spec := openBrokerFixture(t)
	broker, kept, err := planOpenBroker(cfg, runtime.Runtime{Name: "docker"}, spec, []byte(openBrokerSnapshot))
	if err != nil {
		t.Fatal(err)
	}
	if got := broker.servers(); strings.Join(got, ",") != "docs,stream,tickets" {
		t.Fatalf("brokered servers = %v", got)
	}
	if strings.Join(broker.scrub, ",") != "DOCS_TOKEN,STREAM_TOKEN,TICKETS_KEY" {
		t.Fatalf("scrubbed variables = %v", broker.scrub)
	}
	for _, server := range []string{"twice", "inside"} {
		if !strings.Contains(strings.Join(kept, "\n"), `"`+server+`"`) {
			t.Errorf("the launch does not say why %q keeps its secret: %v", server, kept)
		}
	}
	if len(kept) != 2 {
		t.Fatalf("kept servers = %v", kept)
	}
	// A stand-in per route, each 64 hex, and a listener the box can name before one exists.
	if len(broker.substitutes) != 3 || len(broker.substitutes[0]) != 64 || broker.substitutes[0] == broker.substitutes[1] {
		t.Fatalf("stand-ins = %v", broker.substitutes)
	}
	servers := broker.plan.brokeredServers(openBrokerListener)
	if servers["docs"].URL != "http://coop-broker:15580/mcp" || servers["stream"].URL != "http://coop-broker:15581/sse" ||
		servers["tickets"].URL != "http://coop-broker:15582/mcp" ||
		servers["tickets"].HeaderKey != "X-Api-Key" || servers["tickets"].Prefix != "key " {
		t.Fatalf("brokered servers = %+v", servers)
	}
	// An Apple workload must never fall through to handing the box a token.
	if broker, kept, err := planOpenBroker(cfg, runtime.Runtime{Name: "container"}, spec, []byte(openBrokerSnapshot)); broker != nil || len(kept) != 0 || err == nil || !strings.Contains(err.Error(), "MCP servers with secrets") {
		t.Fatalf("Apple secrets must fail closed: %v %v %v", broker, kept, err)
	}
	// Other runtimes keep the existing explicit warning by name.
	for name, unreachable := range map[string]func() (*openBroker, []string, error){
		"another runtime": func() (*openBroker, []string, error) {
			return planOpenBroker(cfg, runtime.Runtime{Name: "wrapper"}, spec, []byte(openBrokerSnapshot))
		},
		"a box on no network": func() (*openBroker, []string, error) {
			without := spec
			without.ExtraArgs = []string{"--network", "none"}
			return planOpenBroker(cfg, runtime.Runtime{Name: "docker"}, without, []byte(openBrokerSnapshot))
		},
	} {
		broker, kept, err := unreachable()
		if broker != nil || err != nil || len(kept) != 5 {
			t.Errorf("%s: %v, %v, %v", name, broker, kept, err)
		}
	}
	// A secret with no value is not this run's to refuse: without a broker that server simply
	// failed to authenticate, and it still does — the run starts, and the launch says so.
	blank := openBrokerFixtureWithEnv(t, "TICKETS_KEY=tickets-secret\n")
	broker, kept, err = planOpenBroker(blank.cfg, runtime.Runtime{Name: "docker"}, blank.spec, []byte(openBrokerSnapshot))
	if err != nil {
		t.Fatalf("an unset MCP token refused the run: %v", err)
	}
	if got := broker.servers(); strings.Join(got, ",") != "tickets" {
		t.Fatalf("brokered servers without DOCS_TOKEN = %v", got)
	}
	if !strings.Contains(strings.Join(kept, "\n"), "DOCS_TOKEN") || slices.Contains(broker.scrub, "DOCS_TOKEN") {
		t.Fatalf("a server with no token was not left as it is: kept=%v scrub=%v", kept, broker.scrub)
	}
	if !strings.Contains(strings.Join(kept, "\n"), "set it in "+blank.cfg.EnvFile()) {
		t.Fatalf("the launch does not say where DOCS_TOKEN goes: %v", kept)
	}
	// The hosts entry is how the box finds the helper; an override in the run's own arguments
	// would send its stand-ins somewhere else.
	// Docker takes both name:ip and name=ip.
	for _, args := range [][]string{{"--add-host", "coop-broker:10.0.0.9"}, {"--add-host", "coop-broker=10.0.0.9"},
		{"--add-host=coop-broker=10.0.0.9"}, {"--add-host=coop-broker=::1"}} {
		hijacked := spec
		hijacked.ExtraArgs = args
		if _, _, err := planOpenBroker(cfg, runtime.Runtime{Name: "docker"}, hijacked, []byte(openBrokerSnapshot)); err == nil ||
			!strings.Contains(err.Error(), "remove its --add-host") {
			t.Fatalf("%q for the broker's own name = %v", args, err)
		}
	}
	// A secret it would broker cannot be smuggled back in through -e.
	smuggled := spec
	smuggled.ExtraArgs = []string{"-e", "DOCS_TOKEN=smuggled"}
	if _, _, err := planOpenBroker(cfg, runtime.Runtime{Name: "docker"}, smuggled, []byte(openBrokerSnapshot)); err == nil ||
		!strings.Contains(err.Error(), "cannot enter an agent box through -e") {
		t.Fatalf("a brokered token through -e = %v", err)
	}
}

// The helper joins the box's own network: the one Coop gives it, else the one its runtime arguments
// name — and the default bridge for a box on the host's network, which reaches it there.
func TestOpenBrokerJoinsTheBoxsNetwork(t *testing.T) {
	for name, test := range map[string]struct {
		joined string
		args   []string
		want   string
	}{
		"the services network": {joined: "coop-repo_default", args: []string{"--network", "other"}, want: "coop-repo_default"},
		"no network at all":    {want: "bridge"},
		"the host's network":   {args: []string{"--network=host"}, want: "bridge"},
		"a named network":      {args: []string{"--net", "lab"}, want: "lab"},
		"the last one named":   {args: []string{"--network", "first", "--network=second"}, want: "second"},
	} {
		if got := openBrokerNetwork(test.joined, test.args); got != test.want {
			t.Errorf("%s: helper joins %q, want %q", name, got, test.want)
		}
	}
}

// Record only the ordered build and run calls. A concurrent Docker ps
// can otherwise land in the middle of a long bind-mount argument.
func openBrokerLaunchLog(path string) string {
	return "#!/bin/sh\ncase \"$1\" in build|run) printf '%s\\n' \"$*\" >> " + strconv.Quote(path) + " ;; esac\n"
}

// An open run starts one helper before its box, points every projection at it, keeps the brokered
// secrets out of the box's environment, and removes the helper and its secrets when the run ends.
func TestOpenRunBrokersItsSecretMCPServers(t *testing.T) {
	cfg, spec := openBrokerFixture(t)
	dir := t.TempDir()
	calls, boxEnv := filepath.Join(dir, "calls"), filepath.Join(dir, "box-env")
	shim := filepath.Join(dir, "docker") // its base name is how the runtime reads as Docker
	// The runtime answers as Docker would: the helper image is present, and the helper itself names
	// the address it listens on and then holds its stdin open, as the real one does.
	writeRepoFile(t, shim, openBrokerLaunchLog(calls)+
		"case \"$1 $2\" in \"image inspect\") echo "+gatewayimage.Fingerprint()+"; exit 0 ;; esac\n"+
		"case \"$*\" in *\" broker\") echo 172.18.0.5; cat > /dev/null; exit 0 ;; esac\n"+
		"case \"$1\" in network) exit 1 ;; ps) exit 0 ;; esac\n"+
		"prev=\nfor a in \"$@\"; do [ \"$prev\" = --env-file ] && cat \"$a\" > "+strconv.Quote(boxEnv)+"; prev=$a; done\n")
	if err := os.Chmod(shim, 0o755); err != nil {
		t.Fatal(err)
	}
	artifacts := defaultCompositionArtifactOps()
	var written []string
	write := artifacts.writeFile
	artifacts.writeFile = func(parent, content string) (string, error) {
		written = append(written, content)
		return write(parent, content)
	}
	if code, err := runWithCompositionArtifacts(cfg, runtime.Runtime{Name: shim}, spec, artifacts); err != nil || code != 0 {
		t.Fatalf("open Run = %d, %v", code, err)
	}
	helper, box := "", ""
	for _, line := range strings.Split(strings.TrimSpace(string(mustReadFile(t, calls))), "\n") {
		switch {
		case strings.Contains(line, "--name coop-broker-"):
			helper = line
		case strings.Contains(line, "--label coop=box"):
			box = line
		}
	}
	for _, want := range []string{"run --rm -i ", "--user 65532:65532", "--cap-drop ALL", "--security-opt no-new-privileges", "--read-only",
		"--network bridge", "--label coop=broker", "--label coop.broker=", "--label coop.host=", ",target=" + networkgateway.OpenBrokerConfigPath + ",readonly",
		",target=" + networkgateway.CredentialBrokerPath + ",readonly", gatewayimage.Tag() + " broker"} {
		if !strings.Contains(helper, want) {
			t.Errorf("the helper was started without %q:\n%s", want, helper)
		}
	}
	if !strings.Contains(box, "--add-host=coop-broker:172.18.0.5") {
		t.Fatalf("the box was not given the helper's address:\n%s", box)
	}
	env := string(mustReadFile(t, boxEnv))
	for _, gone := range []string{"docs-secret", "tickets-secret", "stream-secret"} {
		if strings.Contains(env, gone) {
			t.Fatalf("a brokered secret entered the box: %q", env)
		}
	}
	for _, want := range []string{"COOP_MCP_TOKEN_0=", "COOP_MCP_TOKEN_1=", "COOP_MCP_TOKEN_2=", "TWICE_TOKEN=twice-secret", "KEPT=kept"} {
		if !strings.Contains(env, want) {
			t.Fatalf("the box environment lacks %q: %q", want, env)
		}
	}
	projections := strings.Join(written, "\n")
	for _, want := range []string{"http://coop-broker:15580/mcp", "http://coop-broker:15581/sse", "http://coop-broker:15582/mcp",
		"${COOP_MCP_TOKEN_0}", `"key ${COOP_MCP_TOKEN_2}"`, "https://public.example/mcp"} {
		if !strings.Contains(projections, want) {
			t.Errorf("no projection names %q", want)
		}
	}
	for _, gone := range []string{"docs.example", "tickets.example", "stream.example", "DOCS_TOKEN", "TICKETS_KEY", "STREAM_TOKEN"} {
		if strings.Contains(projections, gone) {
			t.Errorf("a projection still names %q", gone)
		}
	}
	// The secrets the helper read are the host's, and the run takes them with it.
	secrets := ""
	for _, field := range strings.Fields(helper) {
		if source, ok := strings.CutPrefix(field, "type=bind,source="); ok && strings.Contains(field, networkgateway.CredentialBrokerPath) {
			secrets, _, _ = strings.Cut(source, ",")
		}
	}
	if secrets == "" {
		t.Fatalf("the helper got no secrets mount:\n%s", helper)
	}
	if _, err := os.Stat(secrets); !os.IsNotExist(err) {
		t.Fatalf("the helper's secrets outlived the run: %v", err)
	}
}

// A session child hands the daemon what its box holds: the helper's listener and a stand-in for a
// brokered server, and the real value only for a server whose secret the box carries anyway.
func TestAnOpenSessionHandsOverStandInsAndNothingElse(t *testing.T) {
	cfg, spec := openBrokerFixture(t)
	broker, _, err := planOpenBroker(cfg, runtime.Runtime{Name: "docker"}, spec, []byte(openBrokerSnapshot))
	if err != nil {
		t.Fatal(err)
	}
	// Built the way box.Run builds it, so a regression in the real rewrite fails this too.
	snapshot := filepath.Join(t.TempDir(), "mcp.json")
	routed, err := mcp.RouteThroughBroker([]byte(openBrokerSnapshot), broker.plan.brokeredServers(openBrokerListener))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapshot, routed, 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "handoff.json")
	child := spec
	child.RunID, child.NetworkClient = "session-run-1", egress.ClientACP
	if err := handOffSessionMCP(child, target, snapshot, agents.MCPConfig{}, broker.mcpStandIns(cfg, spec)); err != nil {
		t.Fatal(err)
	}
	data := string(mustReadFile(t, target))
	// A brokered server is named by its stand-in; a server Coop could not broker keeps the real
	// value the box carries anyway.
	for _, want := range []string{"Bearer " + broker.substitutes[0], "coop-broker:15580", "Bearer twice-secret"} {
		if !strings.Contains(data, want) {
			t.Errorf("the handoff lacks %q:\n%s", want, data)
		}
	}
	for _, gone := range []string{"docs-secret", "tickets-secret", "stream-secret", "docs.example"} {
		if strings.Contains(data, gone) {
			t.Errorf("the handoff carries %q:\n%s", gone, data)
		}
	}
}

// Under `umask 077` the MCP broker's files were written 0400 by the host user, so the helper, which
// reads them as its own UID, could not start. The same umask stopped every native broker on Ryker's
// bundled worker on 2026-10-11.
func TestOpenBrokerFilesStayReadableUnderAPrivateUmask(t *testing.T) {
	previous := syscall.Umask(0o077)
	defer syscall.Umask(previous)
	b := &openBroker{dir: t.TempDir()}
	configPath, secretsPath, err := b.writeFiles([]byte("{}\n"), []byte("{}\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{configPath, secretsPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o444 {
			t.Errorf("%s is %o under umask 077, want 444: the broker's own UID cannot read it", filepath.Base(path), got)
		}
	}
}

func TestOpenBrokerRebuildsStaleImageBeforeLaunching(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "build failure"
		}
		t.Run(name, func(t *testing.T) {
			cfg, spec := openBrokerFixture(t)
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			source := filepath.Join(dir, "context.tar")
			shim := filepath.Join(dir, "docker")
			buildEnd := "exit 0"
			if fail {
				buildEnd = "printf 'discard-one\ndiscard-two\nkeep-three\nkeep-four\nkeep-five\nkeep-six\n' >&2; exit 17"
			}
			body := openBrokerLaunchLog(calls) +
				"case \"$1 $2\" in \"image inspect\") printf 'stale-definition\\n'; exit 0 ;; esac\n" +
				"case \"$1\" in info) printf 'linux/amd64\\n'; exit 0 ;; build) cat > " + strconv.Quote(source) + "; " + buildEnd + " ;; network) exit 1 ;; ps) exit 0 ;; esac\n" +
				"case \"$*\" in *\" broker\") echo 172.18.0.5; cat > /dev/null; exit 0 ;; esac\nexit 0\n"
			writeRepoFile(t, shim, body)
			if err := os.Chmod(shim, 0755); err != nil {
				t.Fatal(err)
			}
			code, err := runWithCompositionArtifacts(cfg, runtime.Runtime{Name: shim}, spec, defaultCompositionArtifactOps())
			raw, readErr := os.ReadFile(calls)
			if readErr != nil {
				t.Fatal(readErr)
			}
			log := string(raw)
			wantBuild := "build --label " + gatewayimage.BuildLabel + "=" + gatewayimage.Fingerprint() + " -t " + gatewayimage.Tag() + " --platform linux/amd64 -"
			buildAt, helperAt, boxAt := strings.Index(log, wantBuild), strings.Index(log, "--name coop-broker-"), strings.Index(log, "--label coop=box")
			if buildAt < 0 {
				t.Fatalf("wrong rebuild: %s", log)
			}
			if data, err := os.ReadFile(source); err != nil || len(data) == 0 {
				t.Fatalf("missing build context: %v", err)
			}
			if fail {
				if err == nil || code == 0 || !strings.Contains(err.Error(), "keep-six") || strings.Contains(err.Error(), "discard-") || helperAt >= 0 || boxAt >= 0 {
					t.Fatalf("failed build launched or lost bounded cause: code=%d err=%v log=%s", code, err, log)
				}
				return
			}
			if err != nil || code != 0 || helperAt <= buildAt || boxAt <= helperAt || !strings.Contains(log, gatewayimage.Tag()+" broker") {
				t.Fatalf("launch order: code=%d err=%v log=%s", code, err, log)
			}
		})
	}
}

// Both helpers beside an open run, the MCP broker and the sign-in broker, run the gateway image by
// tag, so getting it records a use whichever helper asked: an open run with a signed-in agent and
// no MCP file keeps it from reclaim too. A build that fails records nothing and names the image
// for what it is, not for the MCP helper alone.
func TestOpenBrokerImageRecordsItsUse(t *testing.T) {
	for _, current := range []bool{true, false} {
		t.Run(map[bool]string{true: "current image", false: "failed build"}[current], func(t *testing.T) {
			cfg := &config.Config{BoxHome: t.TempDir()}
			label := "stale-definition"
			if current {
				label = gatewayimage.Fingerprint()
			}
			shim := filepath.Join(t.TempDir(), "docker")
			writeRepoFile(t, shim, "#!/bin/sh\n"+
				"case \"$1 $2\" in \"image inspect\") printf '%s\\n' "+strconv.Quote(label)+"; exit 0 ;; esac\n"+
				"case \"$1\" in info) printf 'linux/amd64\\n'; exit 0 ;; build) cat > /dev/null; echo 'no space left' >&2; exit 1 ;; esac\nexit 0\n")
			if err := os.Chmod(shim, 0o755); err != nil {
				t.Fatal(err)
			}
			_, err := ensureOpenBrokerImage(context.Background(), cfg, runtime.Runtime{Name: shim}, nil)
			_, statErr := os.Stat(imageUsePath(cfg, gatewayimage.Tag()))
			if current {
				if err != nil || statErr != nil {
					t.Fatalf("current gateway image: err=%v, use record: %v", err, statErr)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "co:op's credential broker") || strings.Contains(err.Error(), "MCP") {
				t.Fatalf("failed build error = %v", err)
			}
			if statErr == nil {
				t.Fatal("a failed build recorded a use of the gateway image")
			}
		})
	}
}
