package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/mcp"
)

// antigravityAgent runs Google's Antigravity CLI (agy), a closed native binary. Its client keeps
// everything under ~/.gemini — state in antigravity-cli/, MCP servers, skills and subagents in
// config/ — and headless runs offer no way to move it, so the adapter's home is .gemini.
type antigravityAgent struct{}

func init() { register(antigravityAgent{}) }

func (antigravityAgent) Name() string        { return "antigravity" }
func (antigravityAgent) HomeDir() string     { return ".gemini" }
func (antigravityAgent) SkillsCapable() bool { return true }
func (antigravityAgent) DisplayName() string { return "Antigravity CLI" }
func (antigravityAgent) Vendor() string      { return "Google" }

const (
	antigravityVersion = "1.6.5"
	// antigravityBuild names the vendor's build of antigravityVersion in its download path.
	antigravityBuild  = "6315821237141504"
	antigravityBinary = lockedClientRoot + "/native/agy"
	// antigravityState is the client's own folder inside its home.
	antigravityState = "antigravity-cli"
)

// LockedClients pins one vendor archive per platform. The image checks the archive's digest,
// extracts only its antigravity binary, and installs it read-only, which also keeps agy's
// background updater from replacing it: the updater skips a folder it cannot write.
func (antigravityAgent) LockedClients(platform ClientPlatform) []LockedClient {
	if !platform.valid() {
		return nil
	}
	dir, file, digest := "linux-arm", "cli_linux_arm64", "1ee21efa52064c6fee0d2adab72a22cab423c2648e24e933c05cbd76c10fc4e6"
	if platform.Architecture == "amd64" {
		dir, file, digest = "linux-x64", "cli_linux_x64", "0af5de1e4d28115fa7b860a1217a975e80278ffc7d9aac45aeb571ee4b299f06"
	}
	client := LockedClient{Version: antigravityVersion, Binary: "agy", Exec: []string{antigravityBinary}, SetupFile: antigravityFamilySetup,
		RequiredExecutables: []LockedExecutable{{Path: antigravityBinary, Version: antigravityVersion}},
		NativeArtifact: &LockedNativeArtifact{
			URL:    "https://storage.googleapis.com" + antigravityArtifactPath(antigravityVersion, dir, file),
			SHA256: digest, Destination: antigravityBinary, Member: "antigravity",
		}}
	cli, acp := client, client
	cli.Client, acp.Client = egress.ClientCLI, egress.ClientACP
	return []LockedClient{cli, acp}
}

func antigravityArtifactPath(version, dir, file string) string {
	return "/antigravity-public/antigravity-cli/" + version + "-" + antigravityBuild + "/" + dir + "/" + file + ".tar.gz"
}

// UpdateControls: agy has no switch for its updater. The read-only install above is what stops it,
// and no network rule ever admits its update host. The image carries the launcher's family setup.
func (antigravityAgent) UpdateControls() UpdateControls {
	return UpdateControls{Files: []SystemFile{{Path: antigravityFamilySetup, Content: antigravityFamilyScript}}}
}

// Stream: agy reports each step's start and end under its step index in step_update events.
func (antigravityAgent) Stream() StreamSpec {
	return StreamSpec{Format: StreamAntigravityJSON, Flags: []string{"--output-format", "stream-json"}, TrailingArgs: 2}
}

// base is agy without its permission prompts: the box is the sandbox, as with the other agents.
func (antigravityAgent) base(cfg *config.Config) []string {
	b := cfg.Cmd("COOP_ANTIGRAVITY_CMD", "agy --dangerously-skip-permissions")
	if len(b) == 0 {
		b = []string{"agy"}
	}
	return withEffort(withModel(b, cfg.ModelFor("antigravity")), antigravityAgent{}, cfg.EffortFor("antigravity"))
}

func (a antigravityAgent) Interactive(cfg *config.Config) []string { return a.base(cfg) }

// LaunchArgs changes nothing: agy's own -p already runs one prompt and exits.
func (antigravityAgent) LaunchArgs(typed, native []string) []string {
	return slices.Concat(typed, native)
}

var antigravityValueFlags = []string{"--model", "--effort", "--mode", "--settings", "--add-dir", "--agent", "-r", "--resume", "--conversation", "--input-format", "--print-timeout", "--sandbox"}

func (antigravityAgent) InteractiveInvocation(cmd []string) bool {
	return nativeInteractiveCommand(cmd, []string{"-p", "--print", "--prompt", "--output-format", "--help", "-h", "--version", "-v",
		"acp", "agent", "agents", "changelog", "conversations", "install", "mcp", "models", "plugin", "plugins", "remote-control", "update", "usage"}, antigravityValueFlags)
}

// OnePrompt is -p, --print or --prompt: one prompt, then exit.
func (antigravityAgent) OnePrompt(cmd []string) bool {
	return onePromptCommand(cmd, "-p", "--print", "--prompt")
}

func (a antigravityAgent) Headless(cfg *config.Config, prompt string) []string {
	return append(a.base(cfg), "-p", prompt)
}

// HeadlessSession starts a conversation, or continues one agy chose. agy cannot start one under an
// ID Coop picks, so a new session ignores id and its ID comes from the stream's init event, as Codex's
// does.
func (a antigravityAgent) HeadlessSession(cfg *config.Config, prompt, id string, resume bool) ([]string, bool) {
	if !resume {
		return a.Headless(cfg, prompt), true
	}
	if !ValidSessionID(id) {
		return nil, false
	}
	return append(a.base(cfg), "--conversation", id, "-p", prompt), true
}

// ACP is agy's own server. Telemetry is off there (its one switch); the model is applied per session.
func (antigravityAgent) ACP(*config.Config) []string {
	return []string{"agy", "acp", "--disable-telemetry"}
}

// ACPFinalChunk: agy streams no separate commentary phase, so every assistant chunk is answer text.
func (antigravityAgent) ACPFinalChunk(json.RawMessage) bool    { return true }
func (antigravityAgent) ACPProgressChunk(json.RawMessage) bool { return false }

// ACPMissingTranscript is agy's answer to loading a conversation it does not have.
func (antigravityAgent) ACPMissingTranscript(nativeID, detail string) bool {
	return detail == "Session not found: "+nativeID
}

// ACPTurnError: agy (1.5.24 to 1.6.5) reports a failed turn as one message chunk, "⚠ agent executor error: …",
// and then ends the turn with end_turn instead of answering the prompt with an error.
func (antigravityAgent) ACPTurnError(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "⚠ agent executor error:")
}

// ACPModelReplied: agy 1.6.5 follows each model reply with a usage_update that carries the turn's
// token counts, and sends none after its own error. Nothing else tells the two apart: both are
// agent_message_chunk updates with a step's messageId, and both turns end with end_turn. The
// usage_update that opens a turn has no token counts.
func (antigravityAgent) ACPModelReplied(params json.RawMessage) bool {
	var update struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Meta          struct {
				Antigravity struct {
					TurnUsage *struct{} `json:"turnUsage"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"update"`
	}
	return json.Unmarshal(params, &update) == nil && update.Update.SessionUpdate == "usage_update" &&
		update.Update.Meta.Antigravity.TurnUsage != nil
}

// ACPRateLimitSignals: a quota hit is the Google API status RESOURCE_EXHAUSTED.
func (antigravityAgent) ACPRateLimitSignals() []ACPSignal {
	return []ACPSignal{{Value: "RESOURCE_EXHAUSTED"}}
}

// ACPSessionSettings: agy takes a model by session/set_model; its ACP command carries none.
func (antigravityAgent) ACPSessionSettings(target Target) []ACPSessionSetting {
	if target.Model == "" {
		return nil
	}
	return []ACPSessionSetting{{Method: ACPSetModel, Value: target.Model}}
}

func (antigravityAgent) PresetSessionID() bool { return false }

// StartSession ignores id: agy names its own conversations.
func (a antigravityAgent) StartSession(cfg *config.Config, _ string) []string {
	return a.Interactive(cfg)
}

// Resume continues exactly the persisted conversation, never "the latest": a loop or consult in the
// same folder could be the latest.
func (a antigravityAgent) Resume(cfg *config.Config, home, ws, id string) ([]string, bool) {
	if ValidSessionID(id) && slices.Contains(antigravitySessionIDs(home, ws), id) {
		return append(a.base(cfg), a.ResumeArgs(id)...), true
	}
	return a.Interactive(cfg), false
}

func (antigravityAgent) ResumeArgs(id string) []string { return []string{"--conversation", id} }

func (antigravityAgent) SessionIDs(home, cwd string) []string {
	return antigravitySessionIDs(home, cwd)
}

// ProducesSession: every agy run but a maintenance subcommand starts or continues a conversation.
func (antigravityAgent) ProducesSession(args []string) bool {
	for _, arg := range args {
		switch arg {
		case "acp", "agent", "agents", "changelog", "conversations", "install", "mcp", "models", "plugin", "plugins", "remote-control", "update", "usage", "--help", "-h", "--version", "-v":
			return false
		}
	}
	return true
}

// WatchSessions finds the conversations a run wrote by stamping the conversations/<id>.db file agy
// keeps for each before and after it: one the run began is not listed before, and one it continued
// has changed. A run that wrote nothing lists nothing, even though the folder has a last conversation.
func (antigravityAgent) WatchSessions(home, cwd string) func() []string {
	before := antigravitySessionStamps(home, cwd)
	return func() []string {
		var written []string
		for id, stamp := range antigravitySessionStamps(home, cwd) {
			if old, seen := before[id]; !seen || old != stamp {
				written = append(written, id)
			}
		}
		slices.Sort(written)
		return written
	}
}

// antigravitySessionStamps maps each conversation agy lists for cwd to the size and modification time
// of its database and non-empty write-ahead log, which change with every turn. The box writes these
// files, so only regular files count and nothing in them is read.
func antigravitySessionStamps(home, cwd string) map[string]string {
	ids := antigravitySessionIDs(home, cwd)
	stamps := make(map[string]string, len(ids))
	root, err := openAntigravityRoot(home, "conversations")
	if err == nil {
		defer root.Close()
	}
	for _, id := range ids {
		var stamp strings.Builder
		for _, name := range []string{id + ".db", id + ".db-wal"} {
			if err != nil {
				break
			}
			if info, statErr := root.Lstat(name); statErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
				fmt.Fprintf(&stamp, "%s:%d:%d ", name, info.Size(), info.ModTime().UnixNano())
			}
		}
		stamps[id] = stamp.String()
	}
	return stamps
}

// Login is agy's own Google sign-in: it prints a link and takes the pasted code, so it works in a box.
func (antigravityAgent) Login(*config.Config) []string { return []string{"agy", "acp", "--login"} }

func (antigravityAgent) LoginConfig(*config.Config) (MCPConfig, error) { return MCPConfig{}, nil }

// Models are agy's model families; each takes an effort. Illustrative — any ID agy accepts works, and
// the catalog depends on the account: a free Google sign-in offers gemini-4-hydrogen alone (seen live,
// 2026-12-05), which an API key offers too, so it is the example every account can run.
func (antigravityAgent) Models() []string {
	return []string{"gemini-4-hydrogen", "gemini-4-carbon", "gemini-4-neon", "gemini-3.8-flash", "gemini-3.1-pro"}
}

func (antigravityAgent) ExampleModel() string { return "gemini-4-hydrogen" }
func (antigravityAgent) ModelEnv() string     { return "" }

// Effort is agy's --effort. agy refuses a level the model family does not have before it sends
// anything, naming the family, so Coop passes every level through.
func (antigravityAgent) Effort() EffortSpec {
	return EffortSpec{Style: EffortFlagSplit, Flag: "--effort"}
}
func (antigravityAgent) EffortEnv() string { return "" }

// InstructionFile: agy reads ~/.gemini/AGENTS.md as the user's own instructions, and a project's
// AGENTS.md itself. It also reads GEMINI.md, so a project needs no second name for the same file.
func (antigravityAgent) InstructionFile() string { return "AGENTS.md" }

// NativeSubagents: agy loads user subagents from ~/.gemini/config/agents/<name>.md. agy 1.5.24 drops
// a definition that has a model line, even one naming a catalog model, so the lead chooses the model
// when it calls the subagent.
func (antigravityAgent) NativeSubagents() NativeSubagentSupport {
	return NativeSubagentSupport{HomeDir: ".gemini/config/agents", Render: renderAntigravitySubagent, NoModel: true}
}

func renderAntigravitySubagent(role NativeSubagent) (filename, content string) {
	return role.Name + ".md", nativeMarkdown(role.Prompt, [2]string{"name", role.Name}, [2]string{"description", role.Description})
}

// Scaffold: agy reads a project's skills, subagents and workflows from .agents/.
func (antigravityAgent) Scaffold() ScaffoldSpec {
	return ScaffoldSpec{Project: ScaffoldLayout{Dir: ".agents"}}
}

// ModelCatalog lists agy's model families, the IDs a target pairs with an effort. agy's model option
// names them; it sends none when the account has one family, and then its models list names each
// family once per effort, which the catalog folds back into the family.
func (antigravityAgent) ModelCatalog() ModelCatalogSpec {
	return ModelCatalogSpec{ParseACP: func(raw json.RawMessage) []Model {
		if families := ParseACPModelConfig(raw); len(families) > 0 {
			return families
		}
		var doc acpModelCatalog
		if json.Unmarshal(raw, &doc) != nil {
			return nil
		}
		var families []Model
		for _, model := range ParseACPAvailableModels(doc.Models) {
			family := antigravityModelFamily(model.ID)
			if !slices.ContainsFunc(families, func(m Model) bool { return m.ID == family }) {
				families = append(families, Model{ID: family})
			}
		}
		return families
	}}
}

func (antigravityAgent) ReviewOutput(raw string, _ ReviewOutputContract) (string, bool) {
	return raw, true
}
func (antigravityAgent) ReviewFooterLine(string) bool       { return false }
func (antigravityAgent) PlainOutputProbe() PlainOutputProbe { return nil }

// AuthMarker: a signed-in home holds agy's token file; GEMINI_API_KEY selects the Gemini API.
func (antigravityAgent) AuthMarker() (file, envKey string) {
	return antigravityTokenFile, "GEMINI_API_KEY"
}

// CredentialEnvKeys: agy reads only GEMINI_API_KEY, and only with modelProvider "gemini".
func (antigravityAgent) CredentialEnvKeys() []string { return []string{"GEMINI_API_KEY"} }

// ActiveCredentialEnvKeys offers the key unless the account is signed in: a signed-in home gets no
// env authority.
func (a antigravityAgent) ActiveCredentialEnvKeys(_ string, markerPresent bool) []string {
	if markerPresent {
		return nil
	}
	return a.CredentialEnvKeys()
}

// CredentialBroker is the API-key route: agy honors GOOGLE_GEMINI_BASE_URL like Gemini CLI did.
func (antigravityAgent) CredentialBroker() CredentialBrokerSpec {
	return CredentialBrokerSpec{
		CredentialEnv: "GEMINI_API_KEY",
		BaseURLEnv:    "GOOGLE_GEMINI_BASE_URL",
		Upstream:      "generativelanguage.googleapis.com",
		Header:        "x-goog-api-key",
		Method:        "POST",
		Path:          "/v1beta/models/",
		PathPrefix:    true,
		AllowQuery:    true,
		Port:          443,
	}
}

func (antigravityAgent) ConversationStorage() (string, string, []string) {
	return antigravityState, "conversation_summaries.db", []string{"conversations", "annotations", "brain"}
}

// The launcher selects the account family and records trust for this
// workspace on every start. Neither is a change to the person's settings.
func (antigravityAgent) ConversationPreferences(raw []byte, workdir string) ([]byte, error) {
	if err := mcp.RejectDuplicateJSONKeys(raw); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("expected a settings object")
	}
	if family := string(fields["modelProvider"]); family == `"gemini"` || family == `""` {
		delete(fields, "modelProvider")
	}
	if data, found := fields["trustedWorkspaces"]; found {
		var dirs []string
		if err := json.Unmarshal(data, &dirs); err != nil {
			return nil, err
		}
		dirs = slices.DeleteFunc(dirs, func(dir string) bool { return dir == workdir })
		if len(dirs) == 0 {
			delete(fields, "trustedWorkspaces")
		} else {
			fields["trustedWorkspaces"], _ = json.Marshal(dirs)
		}
	}
	if len(fields) == 0 {
		return nil, nil
	}
	return json.Marshal(fields)
}

// NativeMCPFile is the file in the settings dir that holds the person's own MCP servers.
func (antigravityAgent) NativeMCPFile() string { return filepath.Join("config", "mcp_config.json") }

func (a antigravityAgent) SettingsFile() string        { return a.NativeMCPFile() }
func (antigravityAgent) DefaultSettings(string) string { return "" }

// A server definition can contain commands and inline bearer headers.
func (antigravityAgent) SettingsChanges(_, after []byte) ([]string, error) {
	if err := mcp.RejectDuplicateJSONKeys(after); err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(after, &doc); err != nil || doc == nil {
		return nil, fmt.Errorf("expected a settings object")
	}
	if servers, ok := doc["mcpServers"]; ok {
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(servers, &entries); err != nil || entries == nil {
			return nil, fmt.Errorf("expected an MCP server map")
		}
	}
	return []string{"Antigravity MCP settings"}, nil
}

// MCP mounts agy's mcp_config.json. agy sends header values as written — it expands no ${VAR} — so
// the host fills each referenced variable from the run's environment into a file that exists only
// for the run and never enters the account's home.
func (antigravityAgent) MCP(cfg *config.Config, _ string) (MCPConfig, error) {
	if cfg.MCPFile == "" {
		return MCPConfig{}, nil
	}
	content, requiredEnv, err := mcp.GenerateAntigravity(cfg.MCPFile)
	if err != nil {
		return MCPConfig{}, err
	}
	return MCPConfig{Mounts: []MCPMount{{Content: content, BoxPath: cfg.HomeInBox + "/.gemini/config/mcp_config.json", ResolveEnv: true}}, RequiredEnv: requiredEnv}, nil
}

// ACPMCPServers is nil: agy's ACP server reads the mounted mcp_config.json, so passing the servers
// again would register each twice.
func (antigravityAgent) ACPMCPServers(MCPConfig, string, func(string) (string, bool)) (mcp.SessionServers, error) {
	return mcp.SessionServers{}, nil
}

// EnsureDefaults answers agy's first-run screens the way agy suggests: its terminal color scheme
// (agy's default, which it stores nowhere), the terms accepted, and the mounted repository trusted.
// agy records the first two as finished onboarding in cache/onboarding.json and the trust in
// settings.json. The data-use choice on the terms screen lives in the Google account, so skipping
// the screen leaves that setting as it is.
func (a antigravityAgent) EnsureDefaults(cfg *config.Config, workdir string) error {
	return a.RefreshDefaults(cfg, workdir)
}

// RefreshDefaults fills the same answers before every launch: a fork is a new folder in its
// project's shared home, which the seed never trusted.
func (a antigravityAgent) RefreshDefaults(cfg *config.Config, workdir string) error {
	home, err := cfg.AgentSettingsDir(a.Name())
	if err != nil {
		return err
	}
	dir := filepath.Join(home, antigravityState)
	onboarding := filepath.Join(dir, "cache", "onboarding.json")
	om, _, err := readJSONDefaults(onboarding)
	if err != nil {
		return err
	}
	settings := filepath.Join(dir, "settings.json")
	sm, _, err := readJSONDefaults(settings)
	if err != nil {
		return err
	}
	onboarded := ensureTrue(om, "onboardingComplete")
	if ensureTrue(om, "consumerOnboardingComplete") {
		onboarded = true
	}
	if onboarded {
		if err := os.MkdirAll(filepath.Dir(onboarding), 0o700); err != nil {
			return fmt.Errorf("create Antigravity defaults directory: %w", err)
		}
		if err := writeJSONFile(onboarding, om, 0o600); err != nil {
			return err
		}
	}
	if workdir == "" || !ensureAntigravityTrust(sm, workdir) {
		return nil
	}
	return writeJSONFile(settings, sm, 0o600)
}

// ensureAntigravityTrust adds workdir to settings.json's trustedWorkspaces, keeping every entry
// already there. It reports whether it added it.
func ensureAntigravityTrust(m map[string]any, workdir string) bool {
	trusted, _ := m["trustedWorkspaces"].([]any)
	for _, entry := range trusted {
		if entry == workdir {
			return false
		}
	}
	m["trustedWorkspaces"] = append(trusted, workdir)
	return true
}
func (antigravityAgent) DefaultsPublication(*config.Config) ([]ConfigPublication, error) {
	return nil, nil
}
func (antigravityAgent) HomeFallbacks() []HomeFallback { return nil }

// BoxEnv is empty: agy has no telemetry switch outside ACP, so the broker refuses its telemetry host.
func (antigravityAgent) BoxEnv(string) []string { return nil }

// antigravityConversation is the ID of one agy conversation: a UUID.
func antigravityConversation(id string) bool { return ValidSessionID(id) }

// antigravityLastConversation is the conversation agy last ran in cwd, from its own record of that.
func antigravityLastConversation(home, cwd string) string {
	root, err := openAntigravityRoot(home, "cache")
	if err != nil {
		return ""
	}
	defer root.Close()
	f, err := openSessionMetadata(root, "last_conversations.json")
	if err != nil {
		return ""
	}
	defer f.Close()
	var last map[string]string
	if json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&last) != nil {
		return ""
	}
	if id := last[cwd]; antigravityConversation(id) {
		return id
	}
	return ""
}

// antigravitySessionIDs lists the conversations agy keeps for cwd: those its summary database
// places in that folder, plus the folder's last one.
func antigravitySessionIDs(home, cwd string) []string {
	ids := antigravityWorkspaceConversations(home, cwd)
	if last := antigravityLastConversation(home, cwd); last != "" {
		ids = append(ids, last)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// NetworkBundle: the hosts agy calls with the selected credential, by family — the Gemini API for a
// key; Code Assist and Google's user info for a sign-in (captured through a logging broker), plus
// Google's token endpoint, where coop login's box exchanges the pasted code. A run's box holds no
// refresh token, so renewal stays on the host. agy's update host is never listed.
func (a antigravityAgent) NetworkBundle(input NetworkBundleInput) (egress.Bundle, error) {
	sources := []string{"https://storage.googleapis.com" + antigravityArtifactPath(antigravityVersion, "linux-arm", "cli_linux_arm64")}
	if input.AuthMode == "api-key" {
		return directNetworkBundle(a.Name(), "api-key", input, []string{"generativelanguage.googleapis.com"}, sources)
	}
	return directNetworkBundle(a.Name(), "access-file", input, []string{antigravityCodeAssist, "oauth2.googleapis.com", "www.googleapis.com"}, sources)
}

// NetworkAuthSelection: a signed-in account is served through its token file; otherwise the
// account's Gemini API key.
func (antigravityAgent) NetworkAuthSelection(_ string, markerPresent bool) (NetworkAuthSelection, error) {
	if markerPresent {
		return NetworkAuthSelection{AuthMode: "access-file"}, nil
	}
	return NetworkAuthSelection{AuthMode: "api-key", EnvKey: "GEMINI_API_KEY"}, nil
}
