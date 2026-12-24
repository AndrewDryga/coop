package box

import (
	"encoding/json"
	"errors"
	"maps"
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
	launches := map[string]editableHome{}
	launch := func(s personalSnapshot) string {
		t.Helper()
		dir := t.TempDir()
		if err := h.prepareEditable(&spec, adapter, dir, s); err != nil {
			t.Fatal(err)
		}
		launches[dir] = spec.editableHomes["grok"]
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
	if err := h.finishEditable(spec.native, s, launches[first], false, &retain); err != nil {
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
	if err := h.finishEditable(spec.native, s, launches[other], false, &retain); err != nil {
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
	if err := h.finishEditable(spec.native, s, launches[shared], true, &retain); err != nil || review().Pending() {
		t.Fatal("generated config became a proposal", err)
	}
	local := launch(s)
	write(local, "auth.json", "unexpected")
	if err := h.finishEditable(spec.native, s, launches[local], false, &retain); err == nil || review().Pending() {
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
	if err := h.finishEditable(spec.native, s, launches[dir], false, &retain); err != nil {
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

func TestClaudeEditableSettingsAcrossAccounts(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	a, _ := agents.Get("claude")
	adapter := a.(agents.EditableSettings)
	home, err := PrepareNativeHome(t.Context(), cfg, "claude", "work", repo, true)
	if err != nil {
		t.Fatal(err)
	}
	write := func(dir, name, data string) {
		t.Helper()
		if err := config.WriteFileAtomicMode(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(dir, name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	write(home, ".claude.json", `{"editorMode":"vim","theme":{"value":"dark"},"primaryApiKey":"not-a-key","mcpServers":{"old":{}},"projects":{"/old":{}}}`)
	write(home, "history.jsonl", "prior\n")
	type client struct {
		h      personalFolder
		before personalSnapshot
		launch editableHome
		run    *nativeRun
	}
	start := func(account, family string) client {
		t.Helper()
		c := cfg.WithNativeHomes(map[string]string{"claude": home})
		c.SetActiveProfile("claude", account)
		seed, err := a.NativeCredentials().Broker.Seed(family)
		if err != nil {
			t.Fatal(err)
		}
		run := &nativeRun{accounts: []*nativeRunAccount{{agent: a, seed: seed}}}
		spec := RunSpec{Agent: "claude", Homes: true, Repo: repo, Workdir: "/current", ShareACPSessions: true, native: run}
		h, err := selectedPersonalFolder(c, spec, "claude")
		if err != nil {
			t.Fatal(err)
		}
		h = h.settings()
		before, err := h.read()
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := h.prepareEditable(&spec, adapter, dir, before); err != nil {
			t.Fatal(err)
		}
		settings := read(dir, ".claude.json")
		if !strings.Contains(settings, "vim") || !strings.Contains(settings, "/current") || strings.Contains(settings, "/old") || strings.Contains(settings, "primaryApiKey") || strings.Contains(settings, "mcpServers") || strings.Contains(settings, "theme") || strings.Contains(settings, "oauthAccount") != (family == "claude-oauth") {
			t.Fatal("wrong selected preferences, trust, or identity")
		}
		for _, m := range mountedWritables(c, spec) {
			if m.Host == home || m.Box == "/home/node/.claude" && m.Host != dir {
				t.Fatalf("wrong Claude root %+v", m)
			}
		}
		if witness, err := prepareConfigPublication(c, spec); err != nil || !strings.Contains(witness, personalHash([]byte(settings), true)) {
			t.Fatalf("publication misses launch bytes %s %v", witness, err)
		}
		return client{h, before, spec.editableHomes["claude"], run}
	}
	finish := func(s client) error {
		var retain bool
		return s.h.finishEditable(s.run, s.before, s.launch, false, &retain)
	}
	first := start("work", "claude-oauth")
	second := start("other", "apikey")
	write(first.launch.dir, "history.jsonl", "prior\nfirst\n")
	write(second.launch.dir, "history.jsonl", "prior\nsecond\n")
	for _, s := range []client{first, second} {
		if err := finish(s); err != nil {
			t.Fatal(err)
		}
	}
	next := start("personal", "apikey")
	if got := read(next.launch.dir, "history.jsonl"); got != "prior\nfirst\nsecond\n" {
		t.Fatalf("lost recall: %q", got)
	}
	if err := os.Remove(filepath.Join(next.launch.dir, "history.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := finish(next); err != nil {
		t.Fatal(err)
	}
	next = start("personal", "apikey")
	if got := read(next.launch.dir, "history.jsonl"); got != "prior\nfirst\nsecond\n" {
		t.Fatal("lost recall after missing session history")
	}
	write(next.launch.dir, "history.jsonl", "new\n")
	if err := finish(next); err != nil {
		t.Fatal(err)
	}
	archives, _ := filepath.Glob(filepath.Join(next.h.dir, "prior-prompts-*.jsonl"))
	if len(archives) != 1 {
		t.Fatal("missing prior history")
	}
	next = start("personal", "apikey")
	write(next.launch.dir, "api-key", "private fixture")
	if err := finish(next); err == nil {
		t.Fatal("unexpected sign-in was discarded")
	}
	kept, _ := filepath.Glob(filepath.Join(next.h.dir, "personal-recovery-*", "api-key"))
	if len(kept) != 1 {
		t.Fatal("missing private recovery")
	}
	if r, err := ReviewApprovalFiles(cfg, repo); err != nil || r.Pending() {
		t.Fatalf("routine state requested review: %+v %v", r, err)
	}
}

// A partial install cannot suppress the client's next repair attempt.
func TestClaudeMarketplaceReview(t *testing.T) {
	ctx := t.Context()
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	home, err := PrepareNativeHome(ctx, cfg, "claude", "work", repo, false)
	if err != nil {
		t.Fatal(err)
	}
	d, err := resolveHistory(repo)
	if err != nil {
		t.Fatal(err)
	}
	h := personalRoleFolder(cfg, d, "claude", "work", false).plugins()
	before, err := h.read()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(path, body string) {
		t.Helper()
		path = filepath.Join(dir, "plugins", path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("known_marketplaces.json", `{"claude-plugins-official":{"source":{}}}`)
	write("marketplaces/claude-plugins-official/.gcs-sha", "1234567890123456789012345678901234567890")
	a, _ := agents.Get("claude")
	if err := a.(agents.HistorySidecars).RestoreMarketplace(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".claude.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("incomplete marketplace marked installed")
	}
	for range 2 {
		if err := h.savePlugins(dir, before); err != nil {
			t.Fatal(err)
		}
	}
	drafts, _ := filepath.Glob(filepath.Join(h.dir, "plugin-draft-*.json"))
	if len(drafts) != 1 {
		t.Fatalf("duplicate plugin reviews %v", drafts)
	}
	r, err := ReviewApprovalFiles(cfg, repo)
	if err != nil || r.PersonalKind() != "plugins" || len(r.Applicable()) != 1 {
		t.Fatal("missing plugins review", err)
	}
	proposal := h.pluginPath(r.personal.draft.Files["plugins"])
	if err := os.WriteFile(filepath.Join(proposal, "new"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Publish(ctx); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatalf("changed proposal accepted: %v", err)
	}
	r, err = ReviewApprovalFiles(cfg, repo)
	if err != nil || len(r.Applicable()) != 0 {
		t.Fatalf("changed files offered: %v", err)
	}
	if _, err := r.Dismiss(ctx); err != nil {
		t.Fatal(err)
	}
	writeCopyFixture(t, filepath.Join(home, "plugins/installed.json"), "private-value")
	r, err = ReviewApprovalFiles(cfg, repo)
	if err != nil || len(r.Applicable()) != 1 {
		t.Fatal("missing legacy review", err)
	}
	display, _ := json.Marshal(r.Changes)
	if strings.Contains(string(display), "private-value") {
		t.Fatal("plugin contents exposed")
	}
	files, err := ReadApprovalFileText(cfg, repo, r.Digest())
	if err != nil || len(files) != 1 || !strings.HasSuffix(files[0].Path, "plugins/installed.json") || files[0].Operation != "create" || files[0].Change != r.Changes[0].Path {
		t.Fatalf("plugin files: %+v %v", files, err)
	}
	if _, err := r.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	writeCopyFixture(t, filepath.Join(home, "plugins/installed.json"), "changed")
	launch := t.TempDir()
	if _, err := h.launchPlugins(launch); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(launch, "plugins/installed.json")); err != nil || string(b) != "private-value" {
		t.Fatal("did not launch with the reviewed copy", err)
	}
}

func TestClaudePromptTail(t *testing.T) {
	for _, tc := range []struct {
		limit int
		want  string
	}{{5, "last\n"}, {4, ""}, {6, "last\n"}, {10, "past\nlast\n"}} {
		if got := string(recentPrompts([]byte("past\nlast\n"), tc.limit)); got != tc.want {
			t.Fatalf("limit %d: %q", tc.limit, got)
		}
	}
}

// A program's empty marker file asks a person nothing, and what a settings file holds is said in
// fixed words, never with a value or a name from it.
func TestPersonalSettingsLeaveOutEmptyAndHideValues(t *testing.T) {
	files := map[string]personalFile{
		"config/.migrated":   {},
		"config/config.json": {Data: []byte(`{"plugins":{"swarm":{}}}`)},
		"config/emptied":     {},
	}
	draft := personalDraft{Files: files, Base: map[string]string{"config/.migrated": "", "config/config.json": "", "config/emptied": "1"}}
	h := personalFolder{kind: "settings"}
	h.leaveOutEmpty(&draft, map[string]personalFile{"config/emptied": {Data: []byte("x")}})
	if len(draft.Base) != 2 || len(draft.Files) != 2 || slices.Contains(slices.Collect(maps.Keys(draft.Files)), "config/.migrated") {
		t.Fatalf("kept %v", draft.Base)
	}
	for data, want := range map[string]string{
		`{"plugins":{"swarm":{"enabled":true}}}`:                        "Plugins",
		`{"mcpServers":{"private-name":{"command":"private-command"}}}`: "Commands, MCP servers",
		`{"theme":"private-value"}`:                                     "Other settings",
		`{"private env":"x"}`:                                           "Other settings",
		`private-text`:                                                  "Not a JSON file",
	} {
		if got := strings.Join(settingsHold([]byte(data)), ", "); got != want {
			t.Errorf("%s: %q", data, got)
		}
	}
}
