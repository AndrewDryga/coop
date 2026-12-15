package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
)

func TestDecliningSecondImageRenewalKeepsPreviousApproval(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(repo, ".agent", "compose.yml")
	body := []byte("services:\n  web:\n    image: nginx:1\n    volumes: [customer:/data, \"../tls.key:/key:ro\"]\nvolumes:\n  customer:\n    external: true\n    name: customer-data\n")
	if err := os.WriteFile(compose, body, 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}, rt: composeShim{services: []string{"web"}}.build(t), rtSet: true}
	typedAnswers(t, "y", "y")
	if out := captureTerminal(t, func() {
		code, _ := a.cmdUp(nil)
		if code != 0 {
			t.Errorf("first approval exited %d", code)
		}
	}); !strings.Contains(out, "Services ready") {
		t.Fatalf("first approval did not start: %s", out)
	}
	before, ok := box.ApprovedServiceSecrets(repo, compose, body)
	if !ok || len(before.Paths) != 1 || len(before.Volumes) != 1 {
		t.Fatalf("combined initial approval = %+v, %v", before, ok)
	}
	t.Setenv("COOP_TEST_IMAGE_ID", "sha256:"+strings.Repeat("b", 64))
	typedAnswers(t, "y", "n")
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 1 || strings.Contains(out, "[Compose output]") || !strings.Contains(out, "previous approval is unchanged") {
		t.Fatalf("denied renewal = %d:\n%s", code, out)
	}
	after, ok := box.ApprovedServiceSecrets(repo, compose, body)
	if !ok || !reflect.DeepEqual(before, after) {
		t.Fatalf("denied second prompt changed the saved grant:\nbefore=%+v\nafter=%+v", before, after)
	}
	typedAnswers(t, "y", "y")
	out = captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 0 || !strings.Contains(out, "Services ready") || !strings.Contains(out, "nginx:1") || !strings.Contains(out, "→ sha256:"+strings.Repeat("b", 64)) {
		t.Fatalf("approved image renewal = %d:\n%s", code, out)
	}
}

func TestExternalServiceVolumeNeedsTerminalReview(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(repo, ".agent", "compose.yml")
	body := "services:\n  db:\n    image: postgres:18\n    volumes: [customer:/data]\nvolumes:\n  customer:\n    external: true\n    name: customer-data\n"
	if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}, rt: composeShim{services: []string{"db"}}.build(t), rtSet: true}
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 1 || strings.Contains(out, "[Compose output]") || !strings.Contains(out, "terminal") {
		t.Fatalf("nonterminal external-volume start = %d:\n%s", code, out)
	}
	typedAnswers(t, "n")
	out = captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 1 || strings.Contains(out, "[Compose output]") || !strings.Contains(out, "customer-data — read/write (db → /data)") {
		t.Fatalf("declined external-volume start = %d:\n%s", code, out)
	}
	typedAnswers(t, "y")
	out = captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 0 || !strings.Contains(out, "[Compose output]") || !strings.Contains(out, "Docker-volume access approved") {
		t.Fatalf("reviewed external-volume start = %d:\n%s", code, out)
	}
	// A remembered grant saves a terminal operator the repeated question, but never authorizes a
	// script, agent, or unattended startup to attach this global Docker volume.
	out = captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 0 || strings.Contains(out, "Allow these Docker volumes?") {
		t.Fatalf("repeat terminal start = %d:\n%s", code, out)
	}
	initInput = nil
	out = captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 1 || strings.Contains(out, "[Compose output]") {
		t.Fatalf("remembered approval leaked into nonterminal start = %d:\n%s", code, out)
	}
}

// A custom-named volume is not called external, a start without a terminal says that a terminal is
// what every start needs, and Compose's advice to mark the volume external is not passed on: Coop
// attaches it only after review, so Compose never created it.
func TestCustomNamedServiceVolumeMessages(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "services:\n  db:\n    image: postgres:18\n    volumes: [data:/data]\nvolumes:\n  data:\n    name: team-data\n"
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	warning := func(volume string) string {
		return `time="2026-11-06T04:33:40-06:00" level=warning msg="volume \"` + volume +
			`\" already exists but was not created by Docker Compose. Use ` + "`external: true`" + ` to use an existing volume"`
	}
	shim := composeShim{services: []string{"db"}, upProgress: []string{warning("team-data"), warning("other-data"), " Container db-1 Started"}}
	a := &app{cfg: &config.Config{RepoOverride: repo}, rt: shim.build(t), rtSet: true}
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 1 || !strings.Contains(out, "Services that use custom-named Docker volumes start only from a terminal or with coop up --digest, even after approval.") ||
		!strings.Contains(out, "Run coop up at a terminal to review the volumes.") || strings.Contains(out, "every time") {
		t.Fatalf("nonterminal start before approval = %d:\n%s", code, out)
	}
	typedAnswers(t, "n")
	out = captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 1 || !strings.Contains(out, "Custom-named Docker volume access was not approved.") || strings.Contains(out, "External") {
		t.Fatalf("declined custom-named volume = %d:\n%s", code, out)
	}
	typedAnswers(t, "y")
	out = captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 0 || strings.Contains(out, `\"team-data\" already exists`) || !strings.Contains(out, `\"other-data\" already exists`) ||
		!strings.Contains(out, "Container db-1 Started") {
		t.Fatalf("approved custom-named volume start = %d:\n%s", code, out)
	}
	initInput = nil
	out = captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 1 || !strings.Contains(out, "start only from a terminal or with coop up --digest, even after approval.") ||
		!strings.Contains(out, "Run coop up at a terminal.") || strings.Contains(out, "to review the volumes") {
		t.Fatalf("nonterminal start after approval = %d:\n%s", code, out)
	}
}

// Each kind of reviewed volume is called what its Compose declaration makes it.
func TestServiceVolumeKindNamesTheDeclaration(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	for _, tc := range []struct{ uses, volumes, want string }{
		{"[data:/data]", "  data:\n    external: true\n    name: team-data\n", "External Docker volume access was not approved."},
		{"[data:/data]", "  data:\n    name: team-data\n", "Custom-named Docker volume access was not approved."},
		{"[data:/data, shared:/shared]", "  data:\n    name: team-data\n  shared:\n    external: true\n",
			"External and custom-named Docker volume access was not approved."},
		// A declaration no service uses is not part of the review.
		{"[data:/data]", "  data:\n    name: team-data\n  unused:\n    external: true\n", "Custom-named Docker volume access was not approved."},
	} {
		repo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
			t.Fatal(err)
		}
		body := "services:\n  db:\n    image: postgres:18\n    volumes: " + tc.uses + "\nvolumes:\n" + tc.volumes
		if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		a := &app{cfg: &config.Config{RepoOverride: repo}, rt: composeShim{services: []string{"db"}}.build(t), rtSet: true}
		typedAnswers(t, "n")
		var code int
		out := captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
		if code != 1 || !strings.Contains(out, tc.want) {
			t.Errorf("declined %q = %d:\n%s\nwant %q", tc.volumes, code, out, tc.want)
		}
	}
}

func TestVolumeApprovalAndSecretDeclineKeepDecoy(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(repo, ".agent", "compose.yml")
	body := "services:\n  web:\n    image: nginx:1\n    volumes: [customer:/data, \"../tls.key:/tls.key:ro\"]\nvolumes:\n  customer:\n    external: true\n    name: customer-data\n"
	if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}, rt: composeShim{services: []string{"web"}}.build(t), rtSet: true}
	typedAnswers(t, "y", "n")
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 0 || !strings.Contains(out, "[Compose output]") || !strings.Contains(out, "Secret files stay hidden from services") {
		t.Fatalf("volume approved and secret declined = %d:\n%s", code, out)
	}
	data, err := os.ReadFile(compose)
	if err != nil {
		t.Fatal(err)
	}
	if approval, ok := box.ApprovedServiceSecrets(repo, compose, data); ok && slices.Contains(approval.Paths, "tls.key") {
		t.Fatalf("secret was accidentally approved: %v", approval.Paths)
	}
}

func TestVolumeApprovalPromptEscapesRepositoryTerminalControls(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	t.Setenv("NO_COLOR", "1")
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(repo, ".agent", "compose.yml")
	body := "services:\n  db:\n    image: postgres:18\n    volumes: [\"customer:/safe\\u001b[2J\\nFAKE\\u202e\"]\nvolumes:\n  customer:\n    external: true\n    name: customer-data\n"
	if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}, rt: composeShim{services: []string{"db"}}.build(t), rtSet: true}
	typedAnswers(t, "n")
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 1 || strings.Contains(out, "\x1b[2J") || strings.Contains(out, "\u202e") ||
		!strings.Contains(out, `\u001B[2J\u000AFAKE\u202E`) {
		t.Fatalf("approval prompt did not render untrusted fields safely (%d):\n%s", code, out)
	}
}
