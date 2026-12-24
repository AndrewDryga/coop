package box

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestPersonalSettingsSelectedOnce(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	agent, _ := agents.Get("codex")
	selected := func(account string, editor bool) (*config.Config, string) {
		t.Helper()
		c := cfg.Clone()
		c.SetActiveProfile("codex", account)
		home, err := PrepareNativeHome(t.Context(), c, "codex", account, repo, editor)
		if err != nil {
			t.Fatal(err)
		}
		c = c.WithNativeHomes(map[string]string{"codex": home})
		launch, _, err := selectNativeSettings(c, RunSpec{Repo: repo, Agent: "codex", ShareACPSessions: editor}, "codex", agent.(agents.ReviewedSettings), false)
		if err != nil {
			t.Fatal(err)
		}
		return launch, filepath.Join(home, "config.toml")
	}
	review := func() HostFilesReview {
		t.Helper()
		r, err := ReviewApprovalFiles(cfg, repo)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	check := func(c *config.Config, want bool) {
		t.Helper()
		_, names := PersonalMCPNames(c)
		if slices.Contains(names, "sample") != want {
			t.Fatal("server name decision", names)
		}
		for _, render := range []func(*config.Config, string) (agents.MCPConfig, error){agent.MCP, agent.(agents.ControllerJobConfig).ControllerJobMCP} {
			wiring, err := render(c, repo)
			if err != nil || len(wiring.Mounts) != 1 {
				t.Fatalf("render: %+v %v", wiring, err)
			}
			text := wiring.Mounts[0].Content
			if strings.Contains(text, "approved-sample") != want || strings.Contains(text, "later-sample") || !strings.Contains(text, "trust_level") {
				t.Fatalf("unexpected render (want approved=%v): %s", want, text)
			}
		}
	}
	first, path := selected("work", false)
	if review().Pending() {
		t.Fatal("generated trust requested approval")
	}
	const settings = "model = \"approved-sample\"\n[mcp_servers.sample]\ncommand = \"example\"\n"
	write := func(value string) {
		t.Helper()
		if err := config.WriteFileAtomicMode(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(settings)
	check(first, false)
	before, _ := selected("work", false)
	check(before, false)
	r := review()
	write(settings + "# another change\n")
	if _, err := r.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatalf("stale review: %v", err)
	}
	if _, err := review().Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(before, false)
	approved, _ := selected("work", false)
	check(approved, true)
	write("model=\"later-sample\"\n")
	if _, err := review().Dismiss(t.Context()); err != nil {
		t.Fatal(err)
	}
	if review().Pending() {
		t.Fatal("repeated the refusal")
	}
	if b, err := os.ReadFile(path); err != nil || !strings.Contains(string(b), "later-sample") {
		t.Fatal("original lost", err)
	}
	same, _ := selected("work", false)
	check(same, true)
	check(approved, true)
	other, _ := selected("personal", false)
	check(other, false)
	editor, editorPath := selected("work", true)
	check(editor, false)
	if err := os.WriteFile(editorPath, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := review().Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	editor, _ = selected("personal", true)
	check(editor, true)
	if _, ok := approved.WithNativeHomes(map[string]string{}).NativeSettings("codex"); ok {
		t.Fatal("reselecting a home retained settings")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r = review()
	if len(r.Applicable()) != 1 || r.Changes[0].Operation != "delete" {
		t.Fatalf("no removal review: %+v", r)
	}
	if _, err := r.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	reset, _ := selected("work", false)
	check(reset, false)
	if err := os.Symlink("other.toml", path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := selectNativeSettings(reset, RunSpec{Repo: repo, Agent: "codex"}, "codex", agent.(agents.ReviewedSettings), false); err == nil {
		t.Fatal("settings mount accepted a link")
	}
}

func TestPersonalSettingsRetainNativeSizeLimit(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	home, err := PrepareNativeHome(t.Context(), cfg, "codex", "work", repo, false)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "config.toml")
	settings := strings.Repeat("# commentary\n", 100000) + "model=\"my-choice\"\n"
	if err := os.WriteFile(path, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := ReviewApprovalFiles(cfg, repo)
	if err != nil || len(r.Applicable()) != 1 {
		t.Fatalf("large input: %v %+v", err, r)
	}
	if _, err := r.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("#", 4<<20+1)), 0600); err != nil {
		t.Fatal(err)
	}
	r, err = ReviewApprovalFiles(cfg, repo)
	if err != nil || !r.Pending() || len(r.Applicable()) != 0 {
		t.Fatalf("oversize: %v %+v", err, r)
	}
}

func TestGrokEditableSettings(t *testing.T) {
	ctx := t.Context()
	repo := t.TempDir()
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
	seedCanonicalFixture(t, cfg, "grok", "default")
	home, err := PrepareNativeHome(ctx, cfg, "grok", "default", repo, false)
	if err != nil {
		t.Fatal(err)
	}
	cfg = cfg.WithNativeHomes(map[string]string{"grok": home})
	spec := RunSpec{Repo: repo, Homes: true, AgentCommand: true, Agent: "grok"}
	spec.native, err = planNativeAccounts(ctx, cfg, runtime.Runtime{}, spec, true)
	if err != nil || spec.native == nil {
		t.Fatal(err)
	}
	a, _ := agents.Get("grok")
	adapter := a.(agents.EditableSettings)
	h, err := selectedPersonalFolder(cfg, spec, "grok")
	if err != nil {
		t.Fatal(err)
	}
	h = h.settings()
	selectHome := func() (*config.Config, personalSnapshot) {
		t.Helper()
		c, s, err := selectNativeSettings(cfg, spec, "grok", adapter, false)
		if err != nil {
			t.Fatal(err)
		}
		return c, s
	}
	launch := func(s personalSnapshot) string {
		t.Helper()
		dir := t.TempDir()
		if err := h.prepareEditable(&spec, adapter, dir, s); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "auth.json")); err != nil {
			t.Fatal("missing public marker", err)
		}
		return dir
	}
	write := func(dir, leaf, value string) {
		t.Helper()
		if err := config.WriteFileAtomicMode(filepath.Join(dir, leaf), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	review := func() HostFilesReview {
		t.Helper()
		r, err := ReviewApprovalFiles(cfg, repo)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	const body = "model=\"personal\"\n[mcp_servers.sample]\ncommand=\"private-value\"\n"
	c, s := selectHome()
	if review().Pending() {
		t.Fatal("startup requested approval without an edit")
	}
	first, other := launch(s), launch(s)
	var retain bool
	write(first, "config.toml", body)
	if err := h.finishEditable(spec.native, s, first, false, &retain); err != nil {
		t.Fatal(err)
	}
	r := review()
	if r.PersonalKind() != "settings" || len(r.Applicable()) != 1 {
		t.Fatalf("unexpected review %+v", r)
	}
	if out, err := json.Marshal(r); err != nil || strings.Contains(string(out), "private-value") {
		t.Fatal("settings in review", err)
	}
	raw := r.personal.id + ".raw"
	write(h.dir, raw, "changed")
	if _, err := r.Publish(ctx); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatalf("changed review copy: %v", err)
	}
	write(h.dir, raw, body)
	if _, err := review().Publish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "kept-"+raw)); err != nil {
		t.Fatal(err)
	}
	if _, names := PersonalMCPNames(c); slices.Contains(names, "sample") {
		t.Fatal("approval affected a running session")
	}
	write(other, "config.toml", "model=\"other\"")
	if err := h.finishEditable(spec.native, s, other, false, &retain); err != nil {
		t.Fatal(err)
	}
	if r := review(); len(r.Changes) != 1 || r.Changes[0].Conflict == "" {
		t.Fatalf("missing concurrent conflict %+v", r)
	}
	if _, err := review().Dismiss(ctx); err != nil {
		t.Fatal(err)
	}
	c, s = selectHome()
	if _, names := PersonalMCPNames(c); !slices.Contains(names, "sample") {
		t.Fatal("missing approved personal MCP")
	}
	shared := launch(s)
	write(shared, "config.toml", "generated")
	if err := h.finishEditable(spec.native, s, shared, true, &retain); err != nil || review().Pending() {
		t.Fatal("generated config became a proposal", err)
	}
	local := launch(s)
	write(local, "auth.json", "unexpected")
	if err := h.finishEditable(spec.native, s, local, false, &retain); err == nil || review().Pending() {
		t.Fatal("unexpected local sign-in not preserved separately")
	}
	copies, _ := filepath.Glob(filepath.Join(h.dir, "personal-recovery-*", "auth.json"))
	if len(copies) != 1 {
		t.Fatal(copies)
	}
	if data, err := os.ReadFile(copies[0]); err != nil || string(data) != "unexpected" {
		t.Fatal("lost recovery copy", err)
	}
	dir := launch(s)
	if err := os.Remove(filepath.Join(dir, "config.toml")); err != nil {
		t.Fatal(err)
	}
	if err := h.finishEditable(spec.native, s, dir, false, &retain); err != nil {
		t.Fatal(err)
	}
	if r := review(); len(r.Applicable()) != 1 || r.Changes[0].Operation != "delete" {
		t.Fatal("deletion not proposed")
	}
	if _, err := review().Publish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, fresh := selectHome(); len(fresh.Files) != 0 || review().Pending() {
		t.Fatal("deletion did not persist")
	}
	history := filepath.Join(home, "sessions")
	if err := os.Remove(history); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), history); err != nil {
		t.Fatal(err)
	}
	if err := h.prepareEditable(&spec, adapter, t.TempDir(), s); err == nil {
		t.Fatal("linked history accepted")
	}
}

func TestAntigravityPersonalConfigReview(t *testing.T) {
	ctx := t.Context()
	repo := t.TempDir()
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	home, err := PrepareNativeHome(ctx, cfg, "antigravity", "default", repo, false)
	if err != nil {
		t.Fatal(err)
	}
	cfg = cfg.WithNativeHomes(map[string]string{"antigravity": home})
	spec := RunSpec{Repo: repo, Agent: "antigravity"}
	a, _ := agents.Get(spec.Agent)
	h, err := selectedPersonalFolder(cfg, spec, spec.Agent)
	if err != nil {
		t.Fatal(err)
	}
	h = h.settings()
	file := "mcp_config.json"
	const settings = `{"mcpServers":{"personal":{"command":"node","args":["helper.js","private-value"]}}}`
	write := func(dir, name, body string) { t.Helper(); writeCopyFixture(t, filepath.Join(dir, name), body) }
	review := func() HostFilesReview {
		t.Helper()
		r, err := ReviewApprovalFiles(cfg, repo)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	selectHome := func() (*config.Config, personalSnapshot) {
		t.Helper()
		c, s, err := selectNativeSettings(cfg, spec, spec.Agent, a.(agents.ReviewedSettings), false)
		if err != nil {
			t.Fatal(err)
		}
		return c, s
	}
	old := filepath.Join(home, "config")
	write(old, file, "")
	if review().Pending() {
		t.Fatal("generated placeholder requested approval")
	}
	write(old, file, settings)
	write(old, "helper.js", "private-code")
	previous, s := selectHome()
	if _, names := PersonalMCPNames(previous); slices.Contains(names, "personal") {
		t.Fatal("unreviewed server selected")
	}
	r := review()
	if len(r.Applicable()) != 2 {
		t.Fatalf("missing files: %+v", r)
	}
	if data, err := json.Marshal(r); err != nil || strings.Contains(string(data), "private-") {
		t.Fatal("approval exposed credentials", err)
	}
	if _, err := r.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	chosen, s := selectHome()
	if _, names := PersonalMCPNames(chosen); !slices.Contains(names, "personal") {
		t.Fatal("approval did not reach the launch")
	}
	if _, names := ReviewMCPNames(cfg, repo); !slices.Contains(names, "personal") {
		t.Fatal("approval did not reach name checks")
	}
	if _, names := PersonalMCPNames(previous); slices.Contains(names, "personal") {
		t.Fatal("launch changed after approval")
	}
	first, later := t.TempDir(), t.TempDir()
	for _, dir := range []string{first, later} {
		if err := seedPersonalFiles(dir, s.Files); err != nil {
			t.Fatal(err)
		}
	}
	write(first, "helper.js", "updated")
	write(first, file, "{}")
	write(first, "agents/ignored.md", "role")
	if err := h.save(ctx, s, first); err != nil {
		t.Fatal(err)
	}
	r = review()
	if len(r.Applicable()) != 2 {
		t.Fatal(r.Changes)
	}
	raw := filepath.Join(h.dir, r.personal.id+".raw")
	write(raw, "helper.js", "changed")
	if _, err := r.Publish(ctx); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatalf("changed raw copy: %v", err)
	}
	if len(review().Applicable()) != 0 {
		t.Fatal("partial configuration eligible")
	}
	write(raw, "helper.js", "updated")
	if _, err := r.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	write(later, file, strings.Replace(settings, "personal", "different", 1))
	if err := h.save(ctx, s, later); err != nil {
		t.Fatal(err)
	}
	if r := review(); len(r.Changes) != 1 || r.Changes[0].Conflict == "" {
		t.Fatal("stale grouped proposal accepted")
	}
	if _, err := review().Dismiss(ctx); err != nil {
		t.Fatal(err)
	}
	_, s = selectHome()
	generated := t.TempDir()
	if err := seedPersonalFiles(generated, s.Files); err != nil {
		t.Fatal(err)
	}
	write(generated, file, strings.Repeat("x", 4<<20+1))
	if err := h.saveInputs(ctx, s, generated, file); err != nil || review().Pending() {
		t.Fatal("generated payload entered draft", err)
	}
	for _, name := range []string{file, "MCP_CONFIG.json", "Agents"} {
		dir := t.TempDir()
		write(dir, name+"/child", "fixture")
		if err := h.save(ctx, s, dir); err == nil {
			t.Fatalf("accepted directory %s", name)
		}
	}
}
