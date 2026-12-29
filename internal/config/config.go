// Package config resolves Coop settings from environment variables and an
// optional conf file, with XDG-based defaults. Every COOP_* setting follows the
// same precedence: environment variable, then conf file, then built-in default.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/boxlimit"
	"github.com/AndrewDryga/coop/internal/prose"
)

// Config is the fully-resolved settings for one invocation. It is computed once
// in Load and passed down; process-only presentation settings are the narrow
// exception because the leaf ui package cannot import config.
type Config struct {
	BaseImage string // COOP_BASE_IMAGE — shared base image tag
	Workdir   string // COOP_WORKDIR — where the repo mounts in the box (empty = its real host path)
	HomeInBox string // COOP_HOME_IN_BOX — the box user's home
	Shell     string // COOP_SHELL — `coop shell`'s shell

	ConfigDir          string // COOP_CONFIG_DIR — per-agent auth + settings folder
	nativeAuthorityDir string // daemon-child host reference; never a workload mount or credential copy

	MCPFile       string // COOP_MCP_FILE — the one MCP source of truth
	MCPInBox      string // where MCPFile mounts in the box (Claude's --mcp-config)
	chosenMCPFile string // the path COOP_MCP_FILE named, "" when it fell to the default (MCPFileChosen)

	RuntimeName   string // COOP_RUNTIME — "" means autodetect
	RepoOverride  string // the project, set only in code (coop login's empty folder, tests); "" means the working folder's
	ImageOverride string // COOP_IMAGE — overrides image selection

	Homes         bool // COOP_HOMES — mount the per-agent home dirs
	Network       bool // COOP_NETWORK — join the sibling-services network
	AutoUp        bool // COOP_AUTO_UP — auto-start sibling services (compose up) before a box when a compose file is present
	Cache         bool // COOP_CACHE — mount the shared dependency cache volume
	Caffeinate    bool // COOP_CAFFEINATE — hold a system sleep inhibitor (caffeinate on macOS) while a loop runs
	NoUpdateCheck bool // COOP_NO_UPDATE_CHECK — opt out of the once-a-day update-available check
	StreamTrace   bool // COOP_STREAM_TRACE — persist raw and rendered output for streaming loop attempts
	ACPWarm       bool // COOP_ACP_WARM — keep alternate ACP providers warm (environment only)
	// EvalDisableWebTools is internal trial state, also carried to a loop subprocess.
	// It disables ordinary native search/fetch, not arbitrary authenticated requests.
	EvalDisableWebTools bool
	// EvalLoopStartedFile is internal trial state too (COOP_EVAL_LOOP_STARTED_FILE): the file a
	// loop subprocess creates when it launches its first box, so coop eval can tell a loop that
	// never started from one that ran and left work. Both exit 1.
	EvalLoopStartedFile string

	ServicesNet    string   // COOP_SERVICES_NET — override the services network name
	ACPCarryTokens int      // COOP_ACP_CARRY_TOKENS — per-session budget (≈tokens, ~4 bytes each) for the conversation carried across an ACP provider switch (default 200000)
	TasksFiles     []string // COOP_TASKS — explicit task queue(s) override; empty = derive from .agent/project.yaml (subprojects) else .agent/tasks
	Gate           []string // COOP_GATE — revalidation gate run in the box before a fork merge lands
	ExtraRunArgs   []string // COOP_RUN_ARGS — extra args passed to the container runtime

	// Box resource/privilege caps (docker; skipped on Apple `container`).
	Memory          string // COOP_MEMORY — memory cap, e.g. "4g" (empty = unset)
	CPUs            string // COOP_CPUS — cpu cap, e.g. "2" (empty = unset)
	Pids            string // COOP_PIDS — pids-limit (fork-bomb cap), default 4096; "0"/"unlimited"/"" = off
	NoNewPrivileges bool   // COOP_NO_NEW_PRIVILEGES — pass --security-opt no-new-privileges (default on)
	// COOP_ALLOW_CASE_EXPOSED_SECRETS — start a box even when a hidden file's name is too long to
	// cover under every letter case on a disk that ignores case (default off: refuse)
	AllowCaseExposedSecrets bool
	Egress                  string // COOP_EGRESS — filtered (host-qualified), open, or offline, held as the internal "none"

	ConsultTimeout string // COOP_CONSULT_TIMEOUT — per-peer coop-consult timeout in seconds (empty/0 = unlimited)

	// ProviderTimeouts is the INTERNAL provider-attempt watchdog override
	// ("start=2s,idle=3s,tool=6s"), read only so deterministic fixture tests can shorten the
	// fixed deadlines; it is deliberately not a documented user knob.
	ProviderTimeouts string // COOP_PROVIDER_TIMEOUTS

	Editor    string // COOP_EDITOR — editor for `coop fork review --open` (else $VISUAL/$EDITOR or a detected GUI editor)
	ReviewCmd string // COOP_REVIEW_CMD — full override for `coop fork review` (run via sh -c; gets $COOP_FORK_PATH/$COOP_FORK_NAME/$COOP_REVIEW_REF)

	// BoxHome is ~/.config/coop: the home for conf, mcp.json, and agents/.
	BoxHome string
	// LocalDir is ~/.local/state/coop: what belongs to this machine and never syncs, such as run files,
	// image records, caches and traces. Read it through LocalHome.
	LocalDir string

	conf     map[string]string // the parsed conf file, kept for late per-agent lookups (Cmd)
	confPath string            // where conf was read from, for a late refusal to name
	explicit map[string]bool   // keys the user explicitly set (env or conf) — vs built-in defaults

	activeProfiles  map[string]string // per-run selected credential profile; AgentDir resolves to it
	defaultProfiles map[string]string // per-agent default profile (from DefaultsFile), used when none is selected
	pinnedDefaults  map[string]string // PinDefaultProfile's, which outlive a reload of DefaultsFile
	nativeSettings  map[string]string // immutable settings bytes selected with a repository home
	nativeHomes     map[string]string // explicit runtime settings/history selection, separate from account authority

	activeModels map[string]string // per-run explicit one-off model — the top tier
	targetModels map[string]string // the active rotation target's model, below explicit

	activeEfforts map[string]string // per-run EXPLICIT reasoning effort (target /effort) — the top tier
	targetEfforts map[string]string // the active rotation target's effort, below explicit
	activeFast    map[string]bool   // per-run EXPLICIT fast mode (target +fast) — the top tier
	targetFast    map[string]bool   // the active rotation target's fast mode, below explicit
}

// Explicit reports whether the user explicitly set key (env var or conf file) — false when the
// loaded value is just the built-in default. The .agent/project.yaml box: overlay (box.Run) uses
// it so a committed repo policy fills only the slots the user left unset: an explicit setting
// always wins, and a repo's request for open egress still needs a human's coop approve.
func (c *Config) Explicit(key string) bool { return c.explicit[key] }

// SetEgress records the posture the host resolved for this launch (network
// admission folds the repo's request, the remembered approval and the operator's
// flags into one decision). Marking it explicit keeps a later project-policy
// overlay from deciding the mode a second time.
func (c *Config) SetEgress(mode string) {
	if c.explicit == nil {
		c.explicit = map[string]bool{}
	}
	c.Egress = mode
	c.explicit["COOP_EGRESS"] = true
}

// SetRuntimeLimits fixes one admitted launch's caps without changing the operator config.
// Marking them explicit also carries them through a supervised ACP child.
func (c *Config) SetRuntimeLimits(cpus, memory, pids string) {
	if c.explicit == nil {
		c.explicit = map[string]bool{}
	}
	c.CPUs, c.Memory, c.Pids = cpus, memory, pids
	for _, key := range []string{"COOP_CPUS", "COOP_MEMORY", "COOP_PIDS"} {
		c.explicit[key] = true
	}
}

// Cmd resolves a command setting (COOP_<NAME>_CMD) the same way Load resolves every
// other: environment variable, then conf file, then the built-in default — then splits
// it into words. It lets an agent adapter own its own default command without config
// knowing the agent set.
func (c *Config) Cmd(env, def string) []string {
	if v, ok := os.LookupEnv(env); ok {
		return shellSplit(v)
	}
	if v, ok := c.conf[env]; ok {
		return shellSplit(v)
	}
	return shellSplit(def)
}

// Load resolves the configuration from the environment and conf file. A genuinely absent default
// file is optional; an explicitly selected file or a present invalid file is an operator error.
func Load() (*Config, error) { return load(true, func(_ string, err error) error { return err }) }

// LoadReadable is Load for the commands that help a person repair a broken settings file: it leaves out
// only what Load refuses, and returns those paths. The environment and every other file still count.
func LoadReadable() (c *Config, unread []string, err error) {
	skip := func(path string, _ error) error {
		if !slices.Contains(unread, path) {
			unread = append(unread, path)
		}
		return nil
	}
	if c, err = load(true, skip); err == nil {
		return c, unread, nil
	}
	// coop.conf can be read, and a value in it is refused. If the environment is at fault instead, this
	// fails the same way.
	unread = nil
	c, err = load(false, skip)
	if err != nil {
		return nil, nil, err
	}
	return c, append([]string{c.ConfFile()}, unread...), nil
}

// load asks refuse about each settings file it cannot use, and goes on without the file on nil. It
// reads coop.conf when mainConf is true.
func load(mainConf bool, refuse func(path string, err error) error) (*Config, error) {
	boxHome, err := RootDir()
	if err != nil {
		return nil, err
	}
	// localDir ignores a relative state folder, but eval results would land in it (relativePathError).
	if base := os.Getenv("XDG_STATE_HOME"); base != "" && !filepath.IsAbs(base) {
		return nil, relativePathError("XDG_STATE_HOME", base)
	}
	confPath, explicitConf := os.LookupEnv("COOP_CONF")
	if !explicitConf {
		confPath = filepath.Join(boxHome, "coop.conf")
	} else if mainConf && !filepath.IsAbs(confPath) {
		return nil, relativePathError("COOP_CONF", confPath)
	}
	conf := map[string]string{}
	if mainConf {
		if conf, err = loadMainConf(confPath, explicitConf); err != nil {
			if err := refuse(confPath, err); err != nil {
				return nil, err
			}
		}
	}

	// explicit records every key the user actually SET (env or conf file), as opposed to one that
	// fell to its built-in default — so a committed .agent/project.yaml box: policy can fill the
	// unset ones without ever overriding the user's own choice (Config.Explicit; box.Run overlays).
	explicit := map[string]bool{}
	get := func(key, def string) string {
		if v, ok := os.LookupEnv(key); ok {
			explicit[key] = true
			return v
		}
		if v, ok := conf[key]; ok {
			explicit[key] = true
			return v
		}
		return def
	}
	flag := func(key string, def bool) (bool, error) {
		raw := get(key, strconv.FormatBool(def))
		value, err := parseBool(raw)
		if err != nil {
			return false, configValueError(key, err)
		}
		return value, nil
	}
	positiveInt := func(key string, def int) (int, error) {
		raw := get(key, strconv.Itoa(def))
		value, err := parsePositiveInt(raw)
		if err != nil {
			return 0, configValueError(key, err)
		}
		return value, nil
	}

	homes, err := flag("COOP_HOMES", true)
	if err != nil {
		return nil, err
	}
	network, err := flag("COOP_NETWORK", true)
	if err != nil {
		return nil, err
	}
	autoUp, err := flag("COOP_AUTO_UP", true)
	if err != nil {
		return nil, err
	}
	cache, err := flag("COOP_CACHE", true)
	if err != nil {
		return nil, err
	}
	caffeinate, err := flag("COOP_CAFFEINATE", true)
	if err != nil {
		return nil, err
	}
	noUpdateCheck, err := flag("COOP_NO_UPDATE_CHECK", false)
	if err != nil {
		return nil, err
	}
	streamTrace, err := flag("COOP_STREAM_TRACE", false)
	if err != nil {
		return nil, err
	}
	acpWarm, err := environmentFlag("COOP_ACP_WARM", true)
	if err != nil {
		return nil, err
	}
	if _, err := environmentFlag("COOP_SPINNER", true); err != nil {
		return nil, err
	}
	allowCaseExposedSecrets, err := flag("COOP_ALLOW_CASE_EXPOSED_SECRETS", false)
	if err != nil {
		return nil, err
	}
	noNewPrivileges, err := flag("COOP_NO_NEW_PRIVILEGES", true)
	if err != nil {
		return nil, err
	}
	carryTokens, err := positiveInt("COOP_ACP_CARRY_TOKENS", 200_000)
	if err != nil {
		return nil, err
	}
	if carryTokens > math.MaxInt/4 {
		return nil, configValueError("COOP_ACP_CARRY_TOKENS", advice(fmt.Sprintf("Use a whole number no larger than %d.", math.MaxInt/4)))
	}
	pids, err := parsePids(get("COOP_PIDS", "4096"))
	if err != nil {
		return nil, configValueError("COOP_PIDS", err)
	}
	memory, err := parseMemory(get("COOP_MEMORY", ""))
	if err != nil {
		return nil, configValueError("COOP_MEMORY", err)
	}
	cpus, err := parseCPUs(get("COOP_CPUS", ""))
	if err != nil {
		return nil, configValueError("COOP_CPUS", err)
	}
	// Unset means filtered, the same built-in default network admission resolves to; it stays
	// non-explicit so a project's box.egress can still decide.
	egress, err := parseEgress(get("COOP_EGRESS", "filtered"))
	if err != nil {
		return nil, configValueError("COOP_EGRESS", err)
	}
	consultTimeout, err := parseConsultTimeout(get("COOP_CONSULT_TIMEOUT", "0"))
	if err != nil {
		return nil, configValueError("COOP_CONSULT_TIMEOUT", err)
	}

	c := &Config{
		BaseImage:          get("COOP_BASE_IMAGE", "coop-box"),
		Workdir:            get("COOP_WORKDIR", ""),
		HomeInBox:          get("COOP_HOME_IN_BOX", "/home/node"),
		Shell:              get("COOP_SHELL", "bash"),
		ConfigDir:          get("COOP_CONFIG_DIR", filepath.Join(boxHome, "agents")),
		nativeAuthorityDir: os.Getenv("COOP_NATIVE_AUTHORITY_DIR"),

		RuntimeName:   get("COOP_RUNTIME", ""),
		ImageOverride: get("COOP_IMAGE", ""),

		Homes:               homes,
		Network:             network,
		AutoUp:              autoUp,
		Cache:               cache,
		Caffeinate:          caffeinate,
		NoUpdateCheck:       noUpdateCheck,
		StreamTrace:         streamTrace,
		ACPWarm:             acpWarm,
		EvalDisableWebTools: os.Getenv("COOP_EVAL_DISABLE_WEB_TOOLS") == "1",
		EvalLoopStartedFile: os.Getenv("COOP_EVAL_LOOP_STARTED_FILE"),

		ServicesNet:    get("COOP_SERVICES_NET", ""),
		ACPCarryTokens: carryTokens,
		TasksFiles:     shellSplit(get("COOP_TASKS", "")), // empty → taskQueues derives from .agent/project.yaml
		Gate:           shellSplit(get("COOP_GATE", "")),
		ExtraRunArgs:   shellSplit(get("COOP_RUN_ARGS", "")),

		Memory:                  memory,
		CPUs:                    cpus,
		Pids:                    pids,
		NoNewPrivileges:         noNewPrivileges,
		AllowCaseExposedSecrets: allowCaseExposedSecrets,
		Egress:                  egress,

		ConsultTimeout: consultTimeout,

		ProviderTimeouts: get("COOP_PROVIDER_TIMEOUTS", ""),

		Editor:    get("COOP_EDITOR", ""),
		ReviewCmd: get("COOP_REVIEW_CMD", ""),

		BoxHome:  boxHome,
		LocalDir: localDir(),
		conf:     conf,
		confPath: confPath,
		explicit: explicit,
	}

	c.MCPFile = get("COOP_MCP_FILE", c.DefaultMCPFile())
	if explicit["COOP_MCP_FILE"] {
		c.chosenMCPFile = c.MCPFile
	}
	c.MCPInBox = c.HomeInBox + "/.mcp.json"
	// Checked before anything below touches these paths (relativePathError).
	for _, setting := range [][2]string{{"COOP_CONFIG_DIR", c.ConfigDir}, {"COOP_MCP_FILE", c.MCPFile}, {"COOP_PRESETS_DIR", c.GlobalPresetsDir()}} {
		if hostPath(setting[0], setting[1]) != nil {
			return nil, relativePathError(setting[0], setting[1])
		}
	}
	for _, setting := range [][2]string{{"COOP_WORKDIR", c.Workdir}, {"COOP_HOME_IN_BOX", c.HomeInBox}} {
		if boxPath(setting[1]) != nil {
			return nil, relativePathError(setting[0], setting[1])
		}
	}
	if err := ensurePrivateDirIfPresent(c.ConfigDir); err != nil {
		if err := refuse(c.ConfigDir, err); err != nil {
			return nil, err
		}
	}
	privateFiles := []string{c.EnvFile(), c.DefaultsFile()}
	if c.MCPFile == c.DefaultMCPFile() {
		privateFiles = append(privateFiles, c.MCPFile)
	}
	for _, path := range privateFiles {
		if err := ensurePrivateFileIfPresent(path); err != nil {
			if err := refuse(path, err); err != nil {
				return nil, err
			}
		}
	}
	if c.defaultProfiles, err = loadDefaultsFile(c.DefaultsFile()); err != nil {
		if err := refuse(c.DefaultsFile(), err); err != nil {
			return nil, err
		}
		c.defaultProfiles = map[string]string{}
	}
	if c.nativeAuthorityDir != "" && (!filepath.IsAbs(c.nativeAuthorityDir) || filepath.Clean(c.nativeAuthorityDir) != c.nativeAuthorityDir) {
		return nil, fmt.Errorf("invalid native account authority root")
	}
	if err := c.checkAuthorityDefaults(); err != nil {
		if err := refuse(c.NativeAuthorityConfig().DefaultsFile(), err); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// GlobalPresetsDir is the per-user presets root (~/.config/coop/presets): a second
// location `coop <preset>` and `coop presets` load from when the repo doesn't define
// the name (a repo preset wins a collision). COOP_PRESETS_DIR overrides the path — free
// testability, and it lets a user relocate the folder.
func (c *Config) GlobalPresetsDir() string {
	if v, ok := os.LookupEnv("COOP_PRESETS_DIR"); ok {
		return v
	}
	if v, ok := c.conf["COOP_PRESETS_DIR"]; ok {
		return v
	}
	return filepath.Join(c.BoxHome, "presets")
}

// ACPCarryBytes is the per-session budget, in bytes, for the conversation carried across an
// ACP provider switch — COOP_ACP_CARRY_TOKENS at ~4 bytes per token, defaulting here too so a
// Config built directly (tests) doesn't silently zero the budget.
func (c *Config) ACPCarryBytes() int {
	if c.ACPCarryTokens <= 0 {
		return 200_000 * 4
	}
	return c.ACPCarryTokens * 4
}

// EnvFile is the optional file of KEY=VALUE pairs passed into every box.
func (c *Config) EnvFile() string { return filepath.Join(c.ConfigDir, "env") }

// ConfFile is the coop.conf Load read: COOP_CONF, else the one in the settings folder.
func (c *Config) ConfFile() string { return c.confPath }

// DefaultMCPFile is the shared MCP file beside EnvFile, the one COOP_MCP_FILE replaces.
func (c *Config) DefaultMCPFile() string { return filepath.Join(c.ConfigDir, "mcp.json") }

// MCPFileChosen reports whether MCPFile is still the path COOP_MCP_FILE named. A missing default
// file only means no servers; a chosen path with no file is a mistake a launch must not run past.
// A caller that points MCPFile elsewhere, or blanks it, has made its own choice.
func (c *Config) MCPFileChosen() bool { return c.MCPFile != "" && c.MCPFile == c.chosenMCPFile }

// ChosenMCPFile is the path COOP_MCP_FILE named, "" when it fell to the default. Unlike
// MCPFileChosen it survives a caller that turns MCP off by blanking MCPFile: the env file still
// holds that file's tokens, so a box that keeps them out still needs its names.
func (c *Config) ChosenMCPFile() string { return c.chosenMCPFile }

// Instructions is the optional shared instruction file wired into each agent.
func (c *Config) Instructions() string { return filepath.Join(c.ConfigDir, "INSTRUCTIONS.md") }

// DefaultProfile is the credential profile used when none is selected; profilesSubdir
// is the folder under an agent dir that holds the named profiles.
const (
	DefaultProfile = "default"
	profilesSubdir = "profiles"
)

// AgentDir is the active profile's host folder (see AgentProfileDir). A sign-in box mounts it from
// its staging config; a coding box mounts a native home instead, and what an older login left here
// is only an import source for that home. Defaults to the "default" profile.
func (c *Config) AgentDir(agent string) string {
	return c.AgentProfileDir(agent, c.activeProfile(agent))
}

// WithNativeHomes freezes runtime home selections without repointing host credential readers.
// A non-nil empty selection is deliberate: it authorizes no native home.
func (c *Config) WithNativeHomes(homes map[string]string) *Config {
	out := c.Clone()
	out.nativeSettings = nil
	out.nativeHomes = make(map[string]string, len(homes))
	for provider, home := range homes {
		out.nativeHomes[provider] = home
	}
	return out
}

// NativeAuthorityConfig preserves the selected account while resolving its one
// host authority. Session-private configuration/history must never fork grants.
func (c *Config) NativeAuthorityConfig() *Config {
	if c.nativeAuthorityDir == "" {
		return c
	}
	out := c.Clone()
	out.ConfigDir = c.nativeAuthorityDir
	out.nativeAuthorityDir = ""
	out.nativeHomes = nil
	out.nativeSettings = nil
	// checkAuthorityDefaults read this file when the root was set. If it cannot be read any more, the
	// marks this process already has are nearer the truth than none.
	if marked, err := loadDefaultsFile(out.DefaultsFile()); err == nil {
		out.defaultProfiles = marked
	} else if out.defaultProfiles == nil {
		out.defaultProfiles = map[string]string{}
	}
	for agent, name := range c.pinnedDefaults {
		out.defaultProfiles[agent] = name
	}
	return out
}

func (c *Config) WithNativeAuthorityRoot(root string) (*Config, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return nil, fmt.Errorf("invalid native account authority root")
	}
	out := c.Clone()
	out.nativeAuthorityDir = root
	if err := out.checkAuthorityDefaults(); err != nil {
		return nil, err
	}
	return out, nil
}

// checkAuthorityDefaults refuses an account authority whose defaults file cannot be read, while the
// caller can still report it; NativeAuthorityConfig, which reads it again, returns no error.
func (c *Config) checkAuthorityDefaults() error {
	if c.nativeAuthorityDir == "" {
		return nil
	}
	_, err := loadDefaultsFile((&Config{ConfigDir: c.nativeAuthorityDir}).DefaultsFile())
	return err
}

// NativeHome refuses an absent selection instead of exposing the account's host profile.
func (c *Config) NativeHome(provider string) (string, error) {
	if c != nil {
		if home := c.nativeHomes[provider]; filepath.IsAbs(home) && filepath.Clean(home) == home {
			return home, nil
		}
	}
	return "", fmt.Errorf("%s has no selected repository native home", provider)
}

// WithNativeSettings pins one provider's reviewed input for name checks and
// rendering. An empty selection still means the renderer must not read home.
func (c *Config) WithNativeSettings(provider, body string) *Config {
	out := c.Clone()
	if out.nativeSettings == nil {
		out.nativeSettings = make(map[string]string)
	}
	out.nativeSettings[provider] = body
	return out
}

// NativeSettings returns the input selected for this launch, if any.
func (c *Config) NativeSettings(provider string) (string, bool) {
	body, ok := c.nativeSettings[provider]
	return body, ok
}

// AgentSettingsDir is used by adapter settings renderers, both host sign-in and runtime.
// Once a run selects homes, even an unselected provider must not fall back to account state.
func (c *Config) AgentSettingsDir(provider string) (string, error) {
	if c.nativeHomes != nil {
		return c.NativeHome(provider)
	}
	return c.AgentDir(provider), nil
}

// activeProfile resolves which profile AgentDir uses for agent: a per-run selection wins
// (a target's @account, or the loop's rotation), then the agent's marked default, then the
// built-in DefaultProfile (so an unmarked single login resolves to it).
func (c *Config) activeProfile(agent string) string {
	if p := c.activeProfiles[agent]; p != "" {
		return p
	}
	return c.DefaultProfileOf(agent)
}

// ActiveProfile is the exported reader for activeProfile — the profile a run of agent resolves
// to right now. Used for display (the run/loop banner names which profile is in play).
func (c *Config) ActiveProfile(agent string) string { return c.activeProfile(agent) }

// DefaultsFile marks each agent's default profile (KEY=VALUE, agent=profile): the profile
// an interactive run uses when none is given on the CLI. Managed by
// `coop credentials <agent> <credential> default`.
func (c *Config) DefaultsFile() string { return filepath.Join(c.ConfigDir, "defaults") }

// DefaultProfileOf returns the profile marked default for agent, or the built-in
// DefaultProfile when none is marked.
func (c *Config) DefaultProfileOf(agent string) string {
	if p := c.defaultProfiles[agent]; p != "" {
		return p
	}
	return DefaultProfile
}

// SetDefaultProfile marks name as agent's default profile, persisting it to DefaultsFile and
// updating the in-memory view. The load→modify→write runs under WithLock so concurrent writers
// (e.g. two `coop credentials default` for different agents) don't lose each other's edit.
func (c *Config) SetDefaultProfile(agent, name string) error {
	if err := EnsurePrivateDir(c.ConfigDir); err != nil {
		return err
	}
	err := WithLock(c.DefaultsFile(), func() error {
		data, err := os.ReadFile(c.DefaultsFile())
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read the other agents' default accounts: %w", err)
		}
		// Only this agent's line changes: the file is one people edit by hand too.
		var lines []string
		marked := false
		for line := range strings.Lines(string(data)) {
			line = strings.TrimSuffix(line, "\n")
			if key, _, ok := defaultsEntry(line); ok && key == agent {
				if marked {
					continue // the last of a repeated entry wins on a read, so none may stay
				}
				marked, line = true, agent+"="+name
			}
			lines = append(lines, line)
		}
		if !marked {
			lines = append(lines, agent+"="+name)
		}
		return WriteFileAtomic(c.DefaultsFile(), []byte(strings.Join(lines, "\n")+"\n"))
	})
	if err != nil {
		return err
	}
	if c.defaultProfiles == nil {
		c.defaultProfiles = map[string]string{}
	}
	c.defaultProfiles[agent] = name
	return nil
}

// PinDefaultProfile sets agent's default for this process only, leaving DefaultsFile alone. A child
// of a long-lived session uses it to keep the default its supervisor admitted, though the person
// has since marked another one. It holds in NativeAuthorityConfig too, which rereads the file.
func (c *Config) PinDefaultProfile(agent, name string) {
	if c.defaultProfiles == nil {
		c.defaultProfiles = map[string]string{}
	}
	if c.pinnedDefaults == nil {
		c.pinnedDefaults = map[string]string{}
	}
	c.defaultProfiles[agent] = name
	c.pinnedDefaults[agent] = name
}

// WithLock runs fn while holding an exclusive advisory lock (flock) on a sibling <path>.lock, so a
// load→modify→write of path can't lose a concurrent process's update. Fails CLOSED: when the lock
// file can't be opened or flocked, fn does NOT run and the caller gets an error naming the lock —
// these files pick which credential an unattended run uses, so a silently lost update is worse than
// a refused command (on a healthy system flock on a local file effectively never fails, so this
// costs nothing in normal operation). Linux/darwin only — coop's only targets.
func WithLock(path string, fn func() error) error {
	lock := path + ".lock"
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open config lock %s: %w", lock, err)
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("make config lock %s owner-only: %w", lock, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock config file %s: %w", lock, err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

// WriteFileAtomic is the one path-based atomic writer for Coop's own files: data goes to a
// uniquely-named temp file beside path, is fsynced, and is renamed into place, so a crash leaves
// the old contents or the new ones, never a truncated file, and concurrent writers never clobber a
// shared "<path>.tmp". The folder is fsynced too, so after a nil return a power loss cannot bring
// the old contents back. A new file is owner-only. The variants that write through a held directory
// descriptor or compare before replacing stay with their callers.
func WriteFileAtomic(path string, data []byte) error {
	return writeFileAtomic(path, data, 0o600, false, true)
}

// WriteFileAtomicMode is WriteFileAtomic with an explicit mode for a newly created file. Replacing
// an existing regular file preserves its mode; links and unsupported file types are never replaced.
func WriteFileAtomicMode(path string, data []byte, perm os.FileMode) error {
	return writeFileAtomic(path, data, perm, true, true)
}

// WriteCacheFile is WriteFileAtomic for a record co:op can do without, or that only processes running
// now read: it does not sync the folder, so a power loss can bring the old contents back, never a
// partial file.
func WriteCacheFile(path string, data []byte) error {
	return writeFileAtomic(path, data, 0o600, false, false)
}

// WriteCacheFileMode is WriteCacheFile with the mode rules of WriteFileAtomicMode.
func WriteCacheFileMode(path string, data []byte, perm os.FileMode) error {
	return writeFileAtomic(path, data, perm, true, false)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode, preserveMode, durable bool) error {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("replace %s: expected a regular file, found %s", path, info.Mode().Type())
		}
		if preserveMode {
			perm = info.Mode().Perm()
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect %s before replacement: %w", path, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if err := tmp.Chmod(perm.Perm()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	_, werr := tmp.Write(data)
	if werr == nil {
		werr = tmp.Sync()
	}
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(name)
		if werr != nil {
			return werr
		}
		return cerr
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	if !durable {
		return nil
	}
	if err := syncFolder(filepath.Dir(path)); err != nil && !folderSyncUnsupported(err) {
		return fmt.Errorf("make the new %s durable: %w", path, err)
	}
	return nil
}

// syncFolder makes the names in a folder durable; a variable so a test can observe it.
var syncFolder = func(path string) error {
	dir, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil // moved or removed since the rename, which took effect
	}
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// folderSyncUnsupported reports an error that says only that this folder cannot be synced: it can be
// written but not read, or its filesystem does not sync folders. The rename took effect, so the write
// is no failure. EIO and the rest are.
func folderSyncUnsupported(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTTY) || errors.Is(err, errors.ErrUnsupported)
}

// SetActiveProfile selects which credential profile of agent AgentDir resolves to —
// and therefore which account a launch signs in with; the box mounts that account's native home. The loop calls this to
// rotate between subscriptions; an empty name resets to the default.
func (c *Config) SetActiveProfile(agent, name string) {
	if c.activeProfiles == nil {
		c.activeProfiles = map[string]string{}
	}
	c.activeProfiles[agent] = name
}

// SetActiveModel selects the model a run of agent uses, overriding every other tier —
// only an explicit one-off choice lands here. Empty
// clears the selection, falling back to the lower tiers.
func (c *Config) SetActiveModel(agent, model string) {
	if c.activeModels == nil {
		c.activeModels = map[string]string{}
	}
	c.activeModels[agent] = model
}

// SetTargetModel selects the active rotation target's model — a loop applies it at start and
// on every rotation, so an `opus@work` target runs opus until the rotation moves on. It
// ranks below an explicit one-off target and above every static default. Empty clears it (a bare
// credential target), so resolution falls through to the agent-wide default.
func (c *Config) SetTargetModel(agent, model string) {
	if c.targetModels == nil {
		c.targetModels = map[string]string{}
	}
	c.targetModels[agent] = model
}

// splitModelEffort splits a model spec "model[/effort]" — the shared shape of the COOP_*_MODEL
// env knobs and the target grammar's model+effort slot — into its parts; either may be empty.
// One value carries both axes, so there is no separate COOP_*_EFFORT env var.
func splitModelEffort(spec string) (model, effort string) {
	m, e, _ := strings.Cut(spec, "/")
	return strings.TrimSpace(m), strings.TrimSpace(e)
}

// agentModelSpec is the raw COOP_<AGENT>_MODEL value (env, then conf file — the same precedence
// as every other setting), or "". Its shape is model[/effort], so it seeds BOTH the model and
// the effort default.
func (c *Config) agentModelSpec(agent string) string {
	key := "COOP_" + strings.ToUpper(agent) + "_MODEL"
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return c.conf[key]
}

// AgentModelDefault is the agent-wide default model — the model part of COOP_<AGENT>_MODEL
// (model[/effort]), or "". Resolved late (not in Load) because config doesn't know the agent set.
func (c *Config) AgentModelDefault(agent string) string {
	m, _ := splitModelEffort(c.agentModelSpec(agent))
	return m
}

// ModelFor resolves the model a run of agent should use, most specific first:
//  1. the explicit per-run choice,
//  2. the active rotation target's model (a loop's `opus@work` — re-set on each rotation),
//  3. the agent-wide COOP_<AGENT>_MODEL.
//
// The model is its own axis — never a property of a credential (a credential is just an
// account). "" means no coop-level choice — the agent CLI's own default runs (including a
// model baked into COOP_<AGENT>_CMD, which the adapters never override; see agent.withModel).
func (c *Config) ModelFor(agent string) string {
	if m := c.activeModels[agent]; m != "" {
		return m
	}
	if m := c.targetModels[agent]; m != "" {
		return m
	}
	return c.AgentModelDefault(agent)
}

// SetActiveEffort selects the reasoning effort a run of agent uses, overriding every other
// tier — only an EXPLICIT target /effort lands here. Empty clears it, falling back to the
// lower tiers.
func (c *Config) SetActiveEffort(agent, effort string) {
	if c.activeEfforts == nil {
		c.activeEfforts = map[string]string{}
	}
	c.activeEfforts[agent] = effort
}

// SetTargetEffort selects the active rotation target's effort — applied at loop start and on
// every rotation, below an explicit target /effort and above every static default. Empty
// clears it.
func (c *Config) SetTargetEffort(agent, effort string) {
	if c.targetEfforts == nil {
		c.targetEfforts = map[string]string{}
	}
	c.targetEfforts[agent] = effort
}

// SetActiveFast turns on the provider's fast mode for a run of agent — only an EXPLICIT
// target +fast lands here. False leaves the rotation target's choice.
func (c *Config) SetActiveFast(agent string, fast bool) {
	if c.activeFast == nil {
		c.activeFast = map[string]bool{}
	}
	c.activeFast[agent] = fast
}

// SetTargetFast selects the active rotation target's fast mode — applied at loop start and on
// every rotation, below an explicit target +fast.
func (c *Config) SetTargetFast(agent string, fast bool) {
	if c.targetFast == nil {
		c.targetFast = map[string]bool{}
	}
	c.targetFast[agent] = fast
}

// FastFor reports whether a run of agent uses its provider's fast mode: an explicit +fast on the
// run's target, or on the active rotation target. There is no agent-wide default: fast mode
// costs more, so only a target asks for it.
func (c *Config) FastFor(agent string) bool {
	return c.activeFast[agent] || c.targetFast[agent]
}

// AgentEffortDefault is the agent-wide default reasoning effort — the effort part of
// COOP_<AGENT>_MODEL (its shape is model[/effort], e.g. "opus/high"), or "". One var carries
// both axes, so there is no separate COOP_<AGENT>_EFFORT.
func (c *Config) AgentEffortDefault(agent string) string {
	_, e := splitModelEffort(c.agentModelSpec(agent))
	return e
}

// EffortFor resolves the reasoning effort a run of agent should use, most specific first:
//  1. the explicit per-run choice (target /effort),
//  2. the active rotation target's effort,
//  3. the agent-wide COOP_<AGENT>_MODEL's /effort.
//
// Like the model, effort is its own axis — never a property of a credential. "" means no
// coop-level choice, so the agent CLI's own default applies (see agent.withEffort).
func (c *Config) EffortFor(agent string) string {
	if e := c.activeEfforts[agent]; e != "" {
		return e
	}
	if e := c.targetEfforts[agent]; e != "" {
		return e
	}
	return c.AgentEffortDefault(agent)
}

// AgentProfileDir is the folder where Coop before v11 kept one named login of an agent:
// <ConfigDir>/<agent>/profiles/<name>/ ("" is the profile named "default"). Logins now live under
// credentials/; this folder is only read, to list old account names and to spot a login from
// before v11 that needs coop login again.
func (c *Config) AgentProfileDir(agent, name string) string {
	if name == "" {
		name = DefaultProfile
	}
	return filepath.Join(c.ConfigDir, agent, profilesSubdir, name)
}

// Profiles lists agent's credential profile names from its profiles/ dir, or nothing when the
// agent has never been used (or has no profiles/ dir yet). Any other listing error comes back
// with the names read before it: a profile it hides is not an absent one.
func (c *Config) Profiles(agent string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(c.ConfigDir, agent, profilesSubdir))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, err
}

// xdgConfigHome is the folder that holds Coop's settings folder: XDG_CONFIG_HOME, else ~/.config.
// Without a home folder there is no such place, and the working folder must not stand in for it.
func xdgConfigHome() (string, error) {
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", &Failure{Headline: "Could not find your home folder", Problem: "HOME is not set.",
			Action: "Set HOME to your home folder, or set XDG_CONFIG_HOME."}
	}
	if !filepath.IsAbs(home) {
		return "", relativePathError("HOME", home)
	}
	return filepath.Join(home, ".config"), nil
}

// relativePathError refuses a relative path for a setting that names one of Coop's own folders or
// files on this machine. It would follow the working folder, which is usually a repository Coop's
// boxes mount and you may commit, and put accounts or settings inside it. A path inside the box
// gets the same refusal, before any Docker work: Docker takes no other kind.
func relativePathError(key, value string) error {
	return fmt.Errorf("%s must be an absolute path, not %q", key, value)
}

// hostPath accepts a COOP_CONFIG_DIR, COOP_MCP_FILE or COOP_PRESETS_DIR value: an absolute path, or
// for the last two nothing, which means no MCP file or no global presets.
func hostPath(key, value string) error {
	if filepath.IsAbs(value) || (value == "" && key != "COOP_CONFIG_DIR") {
		return nil
	}
	return advice("Use an absolute path.")
}

// boxPath accepts a COOP_WORKDIR or COOP_HOME_IN_BOX value: a mount target and working folder inside
// the box, so an absolute path. Empty keeps the default.
func boxPath(value string) error {
	if value == "" || filepath.IsAbs(value) {
		return nil
	}
	return advice("Use an absolute path.")
}

// The variables internal/testutil/teststate sets for a test binary: the folder it made, and the
// mark of a live provider run (teststate.LiveEnv). This package cannot import that one.
const (
	testStateRootEnv = "COOP_TEST_STATE_ROOT"
	testLiveEnv      = "COOP_TEST_LIVE_HOMES"
)

// testBinary reports whether this process is a Go test binary, which must keep out of the
// developer's real Coop folders.
func testBinary() bool { return strings.HasSuffix(filepath.Base(os.Args[0]), ".test") }

// CheckTestFolder guards a per-user root that follows a variable a developer's shell may set too:
// XDG_CONFIG_HOME, XDG_STATE_HOME or HOME. It is nil outside tests. In a test binary the variable
// must name a folder inside the temporary folder, where teststate's folder and every t.TempDir
// live; anything else may be the developer's real one. The temporary folder teststate started in
// counts too, for a test that moved TMPDIR. A live provider run chose its folders on purpose and is
// not checked.
func CheckTestFolder(variable, path string) error {
	if !testBinary() || os.Getenv(testLiveEnv) != "" {
		return nil
	}
	if path == "" {
		return fmt.Errorf("a test binary must set %s (internal/testutil/teststate does); without it, tests use the developer's real folder", variable)
	}
	if within(os.TempDir(), path) {
		return nil
	}
	if root := os.Getenv(testStateRootEnv); root != "" && within(filepath.Dir(root), path) {
		return nil
	}
	return fmt.Errorf("a test binary must keep %s inside the temporary folder (internal/testutil/teststate gives it one), not at %s, which may be the developer's real folder", variable, path)
}

// within reports whether path is dir or inside it. It also compares against dir with its links
// resolved, because macOS reaches the temporary folder through /var, a link to /private/var.
func within(dir, path string) bool {
	dirs := []string{dir}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dirs = append(dirs, resolved)
	}
	for _, d := range dirs {
		if rel, err := filepath.Rel(d, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// RootDir is Coop's per-user configuration root. A test binary must name its own with
// XDG_CONFIG_HOME (internal/testutil/teststate does; see CheckTestFolder): the default is the
// developer's real one, and tests that loaded it read the real settings and wrote run files into it.
func RootDir() (string, error) {
	if home := os.Getenv("COOP_HOME"); home != "" {
		if !filepath.IsAbs(home) {
			return "", relativePathError("COOP_HOME", home)
		}
		if err := CheckTestFolder("COOP_HOME", home); err != nil {
			return "", err
		}
		return filepath.Clean(home), nil
	}
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" && !filepath.IsAbs(base) {
		return "", relativePathError("XDG_CONFIG_HOME", base)
	}
	if err := CheckTestFolder("XDG_CONFIG_HOME", os.Getenv("XDG_CONFIG_HOME")); err != nil {
		return "", err
	}
	base, err := xdgConfigHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "coop"), nil
}

// StateHome is the XDG state folder that holds Coop's network authority and eval results:
// XDG_STATE_HOME, else ~/.local/state. A test binary must name its own (see CheckTestFolder): a cli
// test that fell back to the default sealed a run record in the real ~/.local/state/coop/network.
func StateHome() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if err := CheckTestFolder("XDG_STATE_HOME", base); err != nil {
		return "", err
	}
	if base != "" {
		return base, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	return filepath.Join(home, ".local", "state"), nil
}

// ShellSplit exposes shellSplit so other packages can split a committed command setting (e.g. the
// .agent/project.yaml gate:) into argv exactly as Load splits COOP_GATE — one splitter, one rule.
func ShellSplit(s string) []string { return shellSplit(s) }

// shellSplit splits a command string into argv the way a shell word-splits it:
// whitespace separates words, single and double quotes group, and a backslash
// escapes the next character (outside single quotes). It does NOT run a shell — no
// globbing, no variable expansion — so a quoted command setting like
//
//	COOP_GATE='bash -lc "npm test && npm run lint"'
//
// becomes the three args [bash, -lc, "npm test && npm run lint"], not five. Empty or
// all-whitespace input yields a nil slice; an unterminated quote is tolerated (its
// contents run to the end of the string).
func shellSplit(s string) []string {
	const (
		bare = iota
		inSingle
		inDouble
	)
	var args []string
	var cur strings.Builder
	state, started, escaped := bare, false, false
	for _, r := range s {
		switch {
		case escaped: // previous char was a backslash
			cur.WriteRune(r)
			escaped = false
		case state == inSingle:
			if r == '\'' {
				state = bare
			} else {
				cur.WriteRune(r)
			}
		case state == inDouble:
			switch r {
			case '\\':
				escaped = true
			case '"':
				state = bare
			default:
				cur.WriteRune(r)
			}
		case r == '\\':
			escaped, started = true, true
		case r == '\'':
			state, started = inSingle, true
		case r == '"':
			state, started = inDouble, true
		case r == ' ', r == '\t', r == '\n', r == '\r':
			if started {
				args = append(args, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if escaped { // a trailing backslash is taken literally
		cur.WriteByte('\\')
		started = true
	}
	if started {
		args = append(args, cur.String())
	}
	if len(args) == 0 {
		return nil
	}
	return args
}

const maxMainConfLineBytes = 64 << 10

var mainConfigKeys = map[string]struct{}{
	"COOP_ACP_CARRY_TOKENS":           {},
	"COOP_ALLOW_CASE_EXPOSED_SECRETS": {},
	"COOP_AUTO_UP":                    {},
	"COOP_BASE_IMAGE":                 {},
	"COOP_CACHE":                      {},
	"COOP_CAFFEINATE":                 {},
	"COOP_CONFIG_DIR":                 {},
	"COOP_CONSULT_TIMEOUT":            {},
	"COOP_CPUS":                       {},
	"COOP_EDITOR":                     {},
	"COOP_EGRESS":                     {},
	"COOP_GATE":                       {},
	"COOP_HOMES":                      {},
	"COOP_HOME_IN_BOX":                {},
	"COOP_IMAGE":                      {},
	"COOP_MCP_FILE":                   {},
	"COOP_MEMORY":                     {},
	"COOP_NETWORK":                    {},
	"COOP_NO_NEW_PRIVILEGES":          {},
	"COOP_NO_UPDATE_CHECK":            {},
	"COOP_PIDS":                       {},
	"COOP_PRESETS_DIR":                {},
	"COOP_PROVIDER_TIMEOUTS":          {},
	"COOP_REVIEW_CMD":                 {},
	"COOP_RUNTIME":                    {},
	"COOP_RUN_ARGS":                   {},
	"COOP_SERVICES_NET":               {},
	"COOP_SHELL":                      {},
	"COOP_STREAM_TRACE":               {},
	"COOP_TASKS":                      {},
	"COOP_WORKDIR":                    {},
}

// environmentOnlyKeys are settings Coop reads only from its own process environment: where the
// settings live, and how this one session looks or behaves.
var environmentOnlyKeys = map[string]struct{}{
	"COOP_ACP_TRACE": {},
	"COOP_ACP_WARM":  {},
	"COOP_CONF":      {},
	"COOP_HOME":      {},
	"COOP_SPINNER":   {},
	"NO_COLOR":       {},
}

// boxEnvironmentKeys are read inside the box, so they belong in agents/env.
var boxEnvironmentKeys = map[string]struct{}{
	"COOP_CONSULT_STREAM_LIMIT": {},
	"COOP_DELEGATE_TIMEOUT":     {},
}

var booleanMainConfigKeys = map[string]struct{}{
	"COOP_ALLOW_CASE_EXPOSED_SECRETS": {},
	"COOP_AUTO_UP":                    {},
	"COOP_CACHE":                      {},
	"COOP_CAFFEINATE":                 {},
	"COOP_HOMES":                      {},
	"COOP_NETWORK":                    {},
	"COOP_NO_NEW_PRIVILEGES":          {},
	"COOP_NO_UPDATE_CHECK":            {},
	"COOP_STREAM_TRACE":               {},
}

// adapterConfigKeys is populated by the agent registry during package initialization. That
// keeps the provider set in internal/agent while still making a misspelled coop.conf key fail
// closed. Registration is complete before Load can run. A key's value, when not nil, checks the
// setting's value.
var adapterConfigKeys = map[string]func(string) error{}

// RegisterAdapterConfig registers the two coop.conf keys owned by an agent adapter. The agent
// registry calls it from its existing single registration point, so adding an adapter does not
// require a second provider list in config. checkModel, when not nil, checks a COOP_<AGENT>_MODEL
// value by the target grammar this package cannot import.
func RegisterAdapterConfig(name string, checkModel func(string) error) {
	prefix := "COOP_" + strings.ToUpper(name)
	adapterConfigKeys[prefix+"_CMD"] = nil
	adapterConfigKeys[prefix+"_MODEL"] = checkModel
}

// CheckModelSetting checks the COOP_<AGENT>_MODEL value a run of agent reads — the environment's,
// else coop.conf's — by the target grammar, and says where the value came from. It is asked only
// by a launch that falls back to the setting (see ModelSettingFallback), never by Load: a bad or
// stale value for one agent must not stop help, other agents' runs, or commands that run none.
func (c *Config) CheckModelSetting(agent string) error {
	key := "COOP_" + strings.ToUpper(agent) + "_MODEL"
	check := adapterConfigKeys[key]
	if check == nil {
		return nil
	}
	value, where, action := "", "", ""
	if v, ok := os.LookupEnv(key); ok {
		value, where, action = v, "Set in the environment.", "Fix or unset "+key+", or name the model in the target."
	} else if v, ok := c.conf[key]; ok {
		value, where, action = v, "Set in "+c.confPath+".", "Fix or delete the "+key+" line in that file, or name the model in the target."
	} else {
		return nil
	}
	if err := check(value); err != nil {
		return &Failure{Headline: "Invalid value for " + key, Where: where, Problem: err.Error(), Action: action}
	}
	return nil
}

// ModelSettingFallback reports whether ModelFor and EffortFor fall through to COOP_<AGENT>_MODEL,
// because no run choice or rotation target names a model or an effort.
func (c *Config) ModelSettingFallback(agent string) (model, effort bool) {
	return c.activeModels[agent] == "" && c.targetModels[agent] == "",
		c.activeEfforts[agent] == "" && c.targetEfforts[agent] == ""
}

// byteOrderMark may start a settings file some editor saved; it is no part of the first setting.
const byteOrderMark = "\ufeff"

// loadMainConf reads the operator-owned coop.conf. Only the implicit default may be absent;
// once a path is explicit or exists, malformed state is an error rather than permission to fall
// back to Coop's comparatively permissive defaults.
func loadMainConf(path string, explicit bool) (map[string]string, error) {
	out := map[string]string{}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) && !explicit {
			return out, nil
		}
		return nil, mainConfFileError(path, explicit, err)
	}
	if !info.Mode().IsRegular() {
		return nil, mainConfFileError(path, explicit, fmt.Errorf("expected a regular file"))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, mainConfFileError(path, explicit, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, maxMainConfLineBytes), maxMainConfLineBytes)
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), byteOrderMark))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, settingsError(path, lineNumber, "This line is not a setting.", "Write settings as KEY=value, one per line.")
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" {
			return nil, settingsError(path, lineNumber, "This line has no setting name.", "Write settings as KEY=value, one per line.")
		}
		if _, exists := out[key]; exists {
			return nil, settingsError(path, lineNumber, fmt.Sprintf("Setting %q is set twice in this file.", key), "Keep the line you want and delete the other.")
		}
		if problem, action := validateMainConfigKey(key); problem != "" {
			return nil, settingsError(path, lineNumber, problem, action)
		}
		if len(value) > 0 && (value[0] == '\'' || value[0] == '"') {
			if len(value) < 2 || value[len(value)-1] != value[0] {
				return nil, settingsError(path, lineNumber, fmt.Sprintf("Setting %q has an unmatched quote.", key), "Close the quote, or remove both quotes.")
			}
			value = value[1 : len(value)-1]
		}
		if err := validateMainConfigValue(key, value); err != nil {
			return nil, settingsError(path, lineNumber, fmt.Sprintf("Invalid value for %s.", key), err.Error())
		}
		out[key] = value
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, settingsError(path, lineNumber+1, "This line is too long to read.",
				fmt.Sprintf("Keep each setting under %d characters.", maxMainConfLineBytes))
		}
		return nil, settingsError(path, lineNumber+1, "This line could not be read.", fileReason(err))
	}
	return out, nil
}

// settingsError is the one block every problem with the settings file takes: where it is (with the
// line, when a line carries it), what is wrong in a sentence, and the one change that fixes it. The
// offending VALUE never appears — this file may hold a token — and no setting name is guessed.
func settingsError(path string, line int, problem, action string) error {
	where := path
	if line > 0 {
		where = fmt.Sprintf("%s:%d", path, line)
	}
	return &Failure{Headline: "Could not load co:op settings", Where: where, Problem: problem, Action: action}
}

func mainConfFileError(path string, explicit bool, err error) error {
	action := "Fix or remove that file."
	switch {
	case explicit:
		action = "Fix that file, or point COOP_CONF somewhere else."
	case errors.Is(err, syscall.ENOTDIR):
		// The settings file is not the problem: a folder on its path is a file, most often an
		// XDG_CONFIG_HOME that names one.
		action = "A folder on this path is a file. Move that file, or set XDG_CONFIG_HOME to a folder."
	}
	return settingsError(path, 0, fileReason(err), action)
}

// fileReason turns a filesystem error into the one sentence a person can act on: the bare reason
// ("Permission denied."), without the operation and path the block already shows.
func fileReason(err error) string {
	var perr *os.PathError
	if errors.As(err, &perr) {
		err = perr.Err
	}
	msg := err.Error()
	if msg == "" {
		return "It could not be read."
	}
	msg = prose.Start(msg)
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	return msg
}

// validateMainConfigKey answers with the problem and the fix, or two empty strings when the setting
// is one Coop reads. A real setting that this file cannot hold says where it goes instead.
func validateMainConfigKey(key string) (problem, action string) {
	if _, ok := environmentOnlyKeys[key]; ok {
		return key + " can only be set in the environment, not in coop.conf.", "Delete this line, and set it in the environment instead."
	}
	if _, ok := boxEnvironmentKeys[key]; ok {
		return key + " is read inside the box, not from coop.conf.", "Delete this line, and set it in agents/env instead."
	}
	if _, ok := mainConfigKeys[key]; ok {
		return "", ""
	}
	if _, ok := adapterConfigKeys[key]; ok {
		return "", ""
	}
	return fmt.Sprintf("Unknown setting %q.", key), "Check the setting name in this file."
}

func validateMainConfigValue(key, value string) error {
	if _, ok := booleanMainConfigKeys[key]; ok {
		_, err := parseBool(value)
		return err
	}
	switch key {
	case "COOP_ACP_CARRY_TOKENS":
		n, err := parsePositiveInt(value)
		if err == nil && n > math.MaxInt/4 {
			return advice(fmt.Sprintf("Use a whole number no larger than %d.", math.MaxInt/4))
		}
		return err
	case "COOP_CONSULT_TIMEOUT":
		_, err := parseConsultTimeout(value)
		return err
	case "COOP_EGRESS":
		_, err := parseEgress(value)
		return err
	case "COOP_PIDS":
		_, err := parsePids(value)
		return err
	case "COOP_MEMORY":
		_, err := parseMemory(value)
		return err
	case "COOP_CPUS":
		_, err := parseCPUs(value)
		return err
	case "COOP_CONFIG_DIR", "COOP_MCP_FILE", "COOP_PRESETS_DIR":
		return hostPath(key, value)
	case "COOP_WORKDIR", "COOP_HOME_IN_BOX":
		return boxPath(value)
	default:
		return nil
	}
}

// advice is a parser's answer to "what should I type instead?" — a whole sentence, because it is
// read by a person rather than joined into a longer error. It implements error so the parsers keep
// their ordinary (value, error) shape, and configValueError can pass the sentence straight through.
type advice string

func (a advice) Error() string { return string(a) }

// Failure is a settings problem this package could not work around, kept as the PARTS a person
// needs — where it is, what is wrong, and the one change that fixes it — rather than as a rendered
// block: config is a leaf library, and the CLI owns the terminal (internal/importdag_test.go).
// Where is empty when no file carries the problem, Action when there is nothing useful to add.
type Failure struct {
	Headline string
	Where    string
	Problem  string
	Action   string
}

// Error is the one-line form, for a log or a wrap; the CLI draws the parts as a block instead.
// Problem and Action are whole sentences, so they follow each other like sentences do.
func (f *Failure) Error() string {
	parts := []string{f.Headline}
	if f.Where != "" {
		parts = append(parts, f.Where)
	}
	if sentences := strings.TrimSpace(f.Problem + " " + f.Action); sentences != "" {
		parts = append(parts, sentences)
	}
	return strings.Join(parts, ": ")
}

// configValueError refuses ONE setting's value. It names the setting and what to type instead, and
// never echoes the value itself — a settings file and the environment both carry tokens, and the
// person already knows what they wrote. The parsers own the "Use …" sentence, so the accepted values
// come from the code that accepts them.
func configValueError(key string, err error) error {
	return &Failure{Headline: "Invalid value for " + key, Problem: err.Error()}
}

func environmentFlag(key string, def bool) (bool, error) {
	raw, ok := os.LookupEnv(key)
	if !ok {
		return def, nil
	}
	value, err := parseBool(raw)
	if err != nil {
		return false, configValueError(key, err)
	}
	return value, nil
}

func parseBool(value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, advice("Use true or false.")
	}
}

func parsePositiveInt(value string) (int, error) {
	value = strings.TrimSpace(value)
	if !decimalDigits(value) {
		return 0, advice("Use a positive whole number.")
	}
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return 0, advice("Use a positive whole number.")
	}
	return n, nil
}

func parsePids(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || value == "0" || value == "unlimited" {
		return value, nil
	}
	if !decimalDigits(value) {
		return "", advice("Use a positive whole number, or 0/unlimited to remove the limit.")
	}
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return "", advice("Use a positive whole number, or 0/unlimited to remove the limit.")
	}
	return strconv.Itoa(n), nil
}

// parseMemory reads COOP_MEMORY; empty means no limit.
func parseMemory(value string) (string, error) {
	value = strings.TrimSpace(value)
	if _, ok := boxlimit.MemoryBytes(value); value != "" && !ok {
		return "", advice("Use a size such as 512m or 4g.")
	}
	return value, nil
}

// parseCPUs reads COOP_CPUS; empty means no limit.
func parseCPUs(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value != "" && !boxlimit.ValidCPUs(value) {
		return "", advice("Use a number of CPUs such as 0.5 or 2.")
	}
	return value, nil
}

// parseEgress reads COOP_EGRESS as a person writes it. They say offline; the rest of coop keeps the
// internal none (egress.None, which this leaf package cannot import), and none is not an alias.
func parseEgress(value string) (string, error) {
	switch value = strings.TrimSpace(value); value {
	case "open", "filtered":
		return value, nil
	case "offline":
		return "none", nil
	default:
		return "", advice("Use filtered, open or offline.")
	}
}

func parseConsultTimeout(value string) (string, error) {
	value = strings.TrimSpace(value)
	if !decimalDigits(value) {
		return "", advice("Use whole seconds from 0 through 86400.")
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 || n > 86400 {
		return "", advice("Use whole seconds from 0 through 86400.")
	}
	if n == 0 {
		return "", nil
	}
	return strconv.Itoa(n), nil
}

func decimalDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// loadDefaultsFile parses the small agent=profile defaults file. It is provider-owned advisory
// state, not the operator policy in coop.conf; a missing file or malformed entry is skipped while
// the main config reader above stays strict. A file that is there but cannot be read is an error:
// taking it as empty would run every agent on the account named "default" instead of the marked one.
func loadDefaultsFile(path string) (map[string]string, error) {
	out := map[string]string{}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, settingsError(path, 0, fileReason(err), "Make that file readable. It names the default account of each agent.")
	}
	for line := range strings.Lines(string(data)) {
		if key, val, ok := defaultsEntry(line); ok {
			out[key] = val
		}
	}
	return out, nil
}

// defaultsEntry is the agent and profile one line of the defaults file marks; a blank line, a
// comment or a malformed one marks none.
func defaultsEntry(line string) (key, val string, ok bool) {
	line = strings.TrimSpace(strings.TrimPrefix(line, byteOrderMark))
	if strings.HasPrefix(line, "#") {
		return "", "", false
	}
	key, val, ok = strings.Cut(strings.TrimPrefix(line, "export "), "=")
	key, val = strings.TrimSpace(key), strings.TrimSpace(val)
	// Strip one matched pair of surrounding quotes (not a greedy cutset): claude="work" reads
	// as the profile work, and a value with quotes only inside keeps them.
	if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
		val = val[1 : len(val)-1]
	}
	return key, val, ok && key != ""
}

// Clone returns a copy that can be mutated without touching the original. A plain `*cfg` is NOT
// enough: Config carries per-run maps (the explicitly-set keys, and the per-agent profile, model,
// effort and fast-mode tiers) and lists, and a shallow copy shares them — so a caller that "copied the config" to change one
// run's model would silently change every other holder's too, and a concurrent one would race.
// Callers that run several configurations side by side (coop eval) rely on this.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	out := *c
	out.conf = maps.Clone(c.conf)
	out.explicit = maps.Clone(c.explicit)
	out.activeProfiles = maps.Clone(c.activeProfiles)
	out.defaultProfiles = maps.Clone(c.defaultProfiles)
	out.pinnedDefaults = maps.Clone(c.pinnedDefaults)
	out.nativeHomes = maps.Clone(c.nativeHomes)
	out.nativeSettings = maps.Clone(c.nativeSettings)
	out.activeModels = maps.Clone(c.activeModels)
	out.targetModels = maps.Clone(c.targetModels)
	out.activeEfforts = maps.Clone(c.activeEfforts)
	out.targetEfforts = maps.Clone(c.targetEfforts)
	out.activeFast = maps.Clone(c.activeFast)
	out.targetFast = maps.Clone(c.targetFast)
	out.TasksFiles = slices.Clone(c.TasksFiles)
	out.Gate = slices.Clone(c.Gate)
	out.ExtraRunArgs = slices.Clone(c.ExtraRunArgs)
	return &out
}

// SyncService names the file-sync service whose folder holds path, after following links, or "" when
// none does. Sign-ins under one travel to its cloud and other machines, and its conflicts can move or
// remove them. Coop never moves that data itself; coop doctor names the problem and the way out.
func SyncService(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		resolved = path
	}
	for _, part := range strings.Split(filepath.ToSlash(resolved), "/") {
		lower := strings.ToLower(part)
		switch {
		case lower == "dropbox" || strings.HasPrefix(lower, "dropbox ("):
			return "Dropbox"
		case lower == "mobile documents" || lower == "icloud drive" || lower == "icloud~":
			return "iCloud Drive"
		case lower == "google drive" || strings.HasPrefix(lower, "googledrive"):
			return "Google Drive"
		case lower == "onedrive" || strings.HasPrefix(lower, "onedrive -") || strings.HasPrefix(lower, "onedrive-"):
			return "OneDrive"
		}
	}
	return ""
}

// settingsGitignore keeps a settings folder that lives in a dotfiles repository to the files meant to
// be shared. Accounts, tokens (agents/env), history and per-machine records never reach Git.
const settingsGitignore = `# Written by co:op if missing; edit it freely. Only shared settings reach Git.
*
!.gitignore
!coop.conf
!usage-reports.json
!presets/
!presets/**
!agents/
agents/*
!agents/mcp.json
!agents/defaults
!agents/INSTRUCTIONS.md
`

// EnsureSettingsGitignore writes the settings folder's .gitignore if the folder exists and has none.
// It is a courtesy for dotfiles repositories, so a failure is not a reason to stop a command.
func (c *Config) EnsureSettingsGitignore() {
	if c.BoxHome == "" {
		return
	}
	path := filepath.Join(c.BoxHome, ".gitignore")
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return
	}
	if info, err := os.Stat(c.BoxHome); err == nil && info.IsDir() {
		_ = WriteFileAtomic(path, []byte(settingsGitignore))
	}
}

// localDir is this machine's own Coop folder, or "" when no state folder can be named, as in a test
// binary that named none. A Config without one keeps these records in its BoxHome.
func localDir() string {
	state, err := StateHome()
	if err != nil || !filepath.IsAbs(state) {
		return ""
	}
	return filepath.Join(state, "coop")
}

// RunfilesHome is the run files folder in LocalDir, protected like BoxHome: no box mounts it whole. The
// rest of LocalDir holds the network records, which have their own check. "" without a LocalDir.
func (c *Config) RunfilesHome() string {
	if c.LocalDir == "" {
		return ""
	}
	return filepath.Join(c.LocalDir, "runfiles")
}

// LocalRoot is localDir for code with no Config, or "" when no state folder can be named.
func LocalRoot() string { return localDir() }

// LocalHome holds what belongs to this machine: records that a sync service would only spread and
// conflict over. Settings and accounts stay in BoxHome, which people may sync across machines.
func (c *Config) LocalHome() string {
	if c.LocalDir != "" {
		return c.LocalDir
	}
	return c.BoxHome
}

// DropboxRules reports whether Dropbox's rules file at the sync root holds an active rule for path,
// the sign that someone chose what of it syncs. Comment lines don't count, so Dropbox's own commented
// template is no choice. Other sync services have no such file.
func DropboxRules(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		resolved = path
	}
	parts := strings.Split(filepath.ToSlash(resolved), "/")
	for i, part := range parts {
		lower := strings.ToLower(part)
		if lower != "dropbox" && !strings.HasPrefix(lower, "dropbox (") {
			continue
		}
		root := filepath.FromSlash(strings.Join(parts[:i+1], "/"))
		inside := "/" + strings.Join(parts[i+1:], "/")
		data, err := os.ReadFile(filepath.Join(root, "rules.dropboxignore"))
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(data), "\n") {
			rule := strings.TrimPrefix(strings.TrimSpace(line), "!")
			if rule == "" || strings.HasPrefix(rule, "#") {
				continue
			}
			if rule == inside || strings.HasPrefix(rule, inside+"/") {
				return true
			}
		}
		return false
	}
	return false
}
