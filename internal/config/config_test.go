package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func init() {
	// Config is a leaf package, so its unit tests register representative adapters just as the
	// production agent registry does during process initialization.
	for _, name := range []string{"claude", "codex", "foo", "bar"} {
		RegisterAdapterConfig(name, nil)
	}
}

// clearAgentEnv unsets every COOP_* var for the duration of the test and
// restores them afterward, so the host's environment can't skew the defaults.
func clearAgentEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if ok && strings.HasPrefix(k, "COOP_") {
			orig := os.Getenv(k)
			t.Cleanup(func() { os.Setenv(k, orig) })
			os.Unsetenv(k)
		}
	}
}

func TestEvalWebToolsInternalState(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, value := range []string{"", "0", "1"} {
		t.Setenv("COOP_EVAL_DISABLE_WEB_TOOLS", value)
		cfg, err := Load()
		if err != nil || cfg.EvalDisableWebTools != (value == "1") {
			t.Fatalf("internal policy %q: config=%+v, err=%v", value, cfg, err)
		}
	}
}

func mustLoad(t *testing.T) *Config {
	t.Helper()
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func writeMainConf(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "coop.conf")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDefaults(t *testing.T) {
	clearAgentEnv(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)

	c := mustLoad(t)
	if c.BaseImage != "coop-box" {
		t.Errorf("BaseImage = %q, want coop-box", c.BaseImage)
	}
	// Workdir defaults to empty, which box.resolveWorkdir reads as "mount the
	// repo at its real host path" so history is shared across run/loop/acp.
	if c.Workdir != "" || c.HomeInBox != "/home/node" {
		t.Errorf("Workdir=%q HomeInBox=%q", c.Workdir, c.HomeInBox)
	}
	wantDir := filepath.Join(tmp, "coop", "agents")
	if c.ConfigDir != wantDir {
		t.Errorf("ConfigDir = %q, want %q", c.ConfigDir, wantDir)
	}
	if !c.Homes || !c.Network || !c.Cache || !c.Caffeinate || !c.ACPWarm {
		t.Errorf("toggles default on: Homes=%v Network=%v Cache=%v Caffeinate=%v ACPWarm=%v", c.Homes, c.Network, c.Cache, c.Caffeinate, c.ACPWarm)
	}
	if c.NoUpdateCheck {
		t.Error("NoUpdateCheck is opt-in — must default off (the daily check runs by default)")
	}
	if c.StreamTrace {
		t.Error("StreamTrace is opt-in — must default off")
	}
	if c.MCPFile != filepath.Join(wantDir, "mcp.json") {
		t.Errorf("MCPFile = %q", c.MCPFile)
	}
	if c.MCPInBox != "/home/node/.mcp.json" {
		t.Errorf("MCPInBox = %q", c.MCPInBox)
	}
}

// MCPFileChosen answers for a path COOP_MCP_FILE named, in the environment or the conf file, never
// for the default, and no longer once a caller has pointed MCPFile elsewhere or blanked it.
// ChosenMCPFile still names that path then, for the boxes that keep its tokens out.
func TestMCPFileChosenIsThePathTheOperatorNamed(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if c := mustLoad(t); c.MCPFileChosen() || c.MCPFile != c.DefaultMCPFile() || c.ChosenMCPFile() != "" {
		t.Fatalf("default: chosen=%v %q MCPFile=%q", c.MCPFileChosen(), c.ChosenMCPFile(), c.MCPFile)
	}
	chosen := filepath.Join(t.TempDir(), "qa-mcp.json")
	t.Setenv("COOP_CONF", writeMainConf(t, "COOP_MCP_FILE="+chosen+"\n"))
	if c := mustLoad(t); !c.MCPFileChosen() || c.MCPFile != chosen {
		t.Fatalf("conf file: chosen=%v MCPFile=%q", c.MCPFileChosen(), c.MCPFile)
	}
	t.Setenv("COOP_CONF", writeMainConf(t, ""))
	t.Setenv("COOP_MCP_FILE", chosen)
	c := mustLoad(t)
	if !c.MCPFileChosen() || c.MCPFile != chosen {
		t.Fatalf("environment: chosen=%v MCPFile=%q", c.MCPFileChosen(), c.MCPFile)
	}
	for _, path := range []string{"", filepath.Join(t.TempDir(), "mcp.json")} {
		replaced := c.Clone()
		replaced.MCPFile = path
		if replaced.MCPFileChosen() || replaced.ChosenMCPFile() != chosen {
			t.Fatalf("MCPFile %q: chosen=%v, chosen file %q; want false and %q", path, replaced.MCPFileChosen(), replaced.ChosenMCPFile(), chosen)
		}
	}
}

func TestEnvOverrides(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("COOP_BASE_IMAGE", "custom-box")
	t.Setenv("COOP_WORKDIR", "/code")
	t.Setenv("COOP_CLAUDE_CMD", "claude --foo bar")
	t.Setenv("COOP_CACHE", "0")
	t.Setenv("COOP_NETWORK", "false")
	t.Setenv("COOP_CAFFEINATE", "off")
	t.Setenv("COOP_NO_UPDATE_CHECK", "1")
	t.Setenv("COOP_STREAM_TRACE", "yes")
	t.Setenv("COOP_ACP_WARM", "off")

	c := mustLoad(t)
	if c.BaseImage != "custom-box" || c.Workdir != "/code" {
		t.Errorf("env overrides not applied: %q %q", c.BaseImage, c.Workdir)
	}
	if c.Cache || c.Network || c.Caffeinate {
		t.Errorf("toggles should be off: Cache=%v Network=%v Caffeinate=%v", c.Cache, c.Network, c.Caffeinate)
	}
	if !c.NoUpdateCheck {
		t.Error("COOP_NO_UPDATE_CHECK=1 should opt out of the update check")
	}
	if !c.StreamTrace {
		t.Error("COOP_STREAM_TRACE=yes should enable stream tracing")
	}
	if c.ACPWarm {
		t.Error("COOP_ACP_WARM=off should disable editor warm boxes")
	}
}

func TestConfFilePrecedence(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	conf := filepath.Join(t.TempDir(), "coop.conf")
	os.WriteFile(conf, []byte("# comment\nexport COOP_BASE_IMAGE=\"from-conf\"\nCOOP_WORKDIR=/from/conf\n"), 0o644)
	t.Setenv("COOP_CONF", conf)

	c := mustLoad(t)
	if c.BaseImage != "from-conf" {
		t.Errorf("conf value not used: BaseImage=%q", c.BaseImage)
	}
	if c.Workdir != "/from/conf" {
		t.Errorf("conf value not used: Workdir=%q", c.Workdir)
	}

	// Environment must win over the conf file.
	t.Setenv("COOP_BASE_IMAGE", "from-env")
	if c := mustLoad(t); c.BaseImage != "from-env" {
		t.Errorf("env should beat conf: BaseImage=%q", c.BaseImage)
	}
}

func TestMainConfAbsentVersusInvalid(t *testing.T) {
	t.Run("implicit missing is optional", func(t *testing.T) {
		clearAgentEnv(t)
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		if _, err := Load(); err != nil {
			t.Fatalf("implicit missing config: %v", err)
		}
	})
	t.Run("explicit missing is an error", func(t *testing.T) {
		clearAgentEnv(t)
		path := filepath.Join(t.TempDir(), "missing.conf")
		t.Setenv("COOP_CONF", path)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), path) ||
			!strings.Contains(err.Error(), "point COOP_CONF somewhere else") || strings.Contains(err.Error(), ".:") {
			t.Fatalf("explicit missing config error = %v, want path and recovery, no \".:\"", err)
		}
	})
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"missing equals", "COOP_HOMES\n", "This line is not a setting."},
		{"empty key", "=true\n", "This line has no setting name."},
		{"unmatched quote", "COOP_GATE='make check\n", `Setting "COOP_GATE" has an unmatched quote.`},
		{"duplicate key", "COOP_HOMES=true\nCOOP_HOMES=true\n", "is set twice"},
		{"unknown key", "COOP_HOEMS=false\n", `Unknown setting "COOP_HOEMS".`},
		{"relocation key", "COOP_CONF=/tmp/elsewhere\n", "COOP_CONF can only be set in the environment, not in coop.conf."},
		{"environment-only home", "COOP_HOME=/x\n", "COOP_HOME can only be set in the environment, not in coop.conf."},
		{"environment-only spinner", "COOP_SPINNER=0\n", "COOP_SPINNER can only be set in the environment, not in coop.conf."},
		{"environment-only ACP warm", "COOP_ACP_WARM=0\n", "COOP_ACP_WARM can only be set in the environment, not in coop.conf."},
		{"environment-only ACP trace", "COOP_ACP_TRACE=1\n", "COOP_ACP_TRACE can only be set in the environment, not in coop.conf."},
		{"environment-only color", "NO_COLOR=1\n", "NO_COLOR can only be set in the environment, not in coop.conf."},
		{"box setting", "COOP_CONSULT_STREAM_LIMIT=1\n", "COOP_CONSULT_STREAM_LIMIT is read inside the box, not from coop.conf."},
		{"box consult limit", "COOP_CONSULT_STREAM_LIMIT=10\n", "COOP_CONSULT_STREAM_LIMIT is read inside the box, not from coop.conf."},
		{"box delegate timeout", "COOP_DELEGATE_TIMEOUT=3600\n", "COOP_DELEGATE_TIMEOUT is read inside the box, not from coop.conf."},
		{"invalid value", "COOP_CACHE=maybe\n", "Invalid value for COOP_CACHE."},
		{"unread COOP_AGENT_PACKAGES", "COOP_AGENT_PACKAGES=1\n", `Unknown setting "COOP_AGENT_PACKAGES".`},
		{"unread COOP_NO_ASDF", "COOP_NO_ASDF=1\n", `Unknown setting "COOP_NO_ASDF".`},
		{"unread COOP_LOOP_CMD", "COOP_LOOP_CMD=1\n", `Unknown setting "COOP_LOOP_CMD".`},
		{"unread COOP_LOOP_MODEL", "COOP_LOOP_MODEL=1\n", `Unknown setting "COOP_LOOP_MODEL".`},
		{"unread COOP_MAX_REVIEW_ROUNDS", "COOP_MAX_REVIEW_ROUNDS=1\n", `Unknown setting "COOP_MAX_REVIEW_ROUNDS".`},
		{"unread COOP_PREFLIGHT", "COOP_PREFLIGHT=1\n", `Unknown setting "COOP_PREFLIGHT".`},
		{"unread COOP_REPO", "COOP_REPO=1\n", `Unknown setting "COOP_REPO".`},
		{"unread COOP_REVIEW_MODEL", "COOP_REVIEW_MODEL=1\n", `Unknown setting "COOP_REVIEW_MODEL".`},
		{"misspelled adapter", "COOP_CLUADE_CMD=claude\n", `Unknown setting "COOP_CLUADE_CMD".`},
		{"misspelled adapter suffix", "COOP_CODEX_MODLE=gpt\n", `Unknown setting "COOP_CODEX_MODLE".`},
		{"overlong line", "COOP_GATE=" + strings.Repeat("x", maxMainConfLineBytes) + "\n", "This line is too long to read."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearAgentEnv(t)
			path := writeMainConf(t, tc.body)
			t.Setenv("COOP_CONF", path)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), path+":") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want path:line and %q", err, tc.want)
			}
			if strings.Contains(err.Error(), ".:") {
				t.Errorf("Load error = %q glues a sentence to the next part with \".:\"", err)
			}
		})
	}
	t.Run("non-regular file", func(t *testing.T) {
		clearAgentEnv(t)
		path := t.TempDir()
		t.Setenv("COOP_CONF", path)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("directory config error = %v", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		clearAgentEnv(t)
		target := writeMainConf(t, "")
		path := filepath.Join(t.TempDir(), "coop.conf")
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		t.Setenv("COOP_CONF", path)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("symlink config error = %v", err)
		}
	})
	t.Run("unreadable file", func(t *testing.T) {
		clearAgentEnv(t)
		path := writeMainConf(t, "COOP_HOMES=false\n")
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		t.Setenv("COOP_CONF", path)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), path) {
			t.Fatalf("unreadable config error = %v, want path", err)
		}
	})
}

// The one-line form of a settings error, for a log or a wrap, reads like the block the CLI draws:
// the place, then the problem and the fix as sentences, never glued together with ".:".
func TestFailureOneLineForm(t *testing.T) {
	for _, tc := range []struct {
		failure Failure
		want    string
	}{
		{Failure{Headline: "Could not load co:op settings", Where: "/c/coop.conf:2", Problem: "This line is not a setting.", Action: "Write settings as KEY=value, one per line."},
			"Could not load co:op settings: /c/coop.conf:2: This line is not a setting. Write settings as KEY=value, one per line."},
		{Failure{Headline: "Could not load co:op settings", Where: "/c/missing.conf", Problem: "No such file or directory.", Action: "Fix that file, or point COOP_CONF somewhere else."},
			"Could not load co:op settings: /c/missing.conf: No such file or directory. Fix that file, or point COOP_CONF somewhere else."},
		{Failure{Headline: "Invalid value for COOP_PIDS", Problem: "Use a positive whole number."},
			"Invalid value for COOP_PIDS: Use a positive whole number."},
	} {
		if got := tc.failure.Error(); got != tc.want {
			t.Errorf("Error() = %q, want %q", got, tc.want)
		}
	}
}

func TestMainConfSyntaxAndDynamicKeys(t *testing.T) {
	clearAgentEnv(t)
	path := writeMainConf(t, "\n# comment\nexport COOP_BASE_IMAGE='from conf'\nCOOP_CLAUDE_CMD=claude --flag\nCOOP_CODEX_MODEL=gpt-5.6/medium\n")
	t.Setenv("COOP_CONF", path)
	cfg := mustLoad(t)
	if cfg.BaseImage != "from conf" || !slices.Equal(cfg.Cmd("COOP_CLAUDE_CMD", ""), []string{"claude", "--flag"}) {
		t.Fatalf("valid config was not preserved: image=%q cmd=%v", cfg.BaseImage, cfg.Cmd("COOP_CLAUDE_CMD", ""))
	}
	if got := cfg.ModelFor("codex"); got != "gpt-5.6" {
		t.Fatalf("dynamic model = %q", got)
	}
}

// TestSettingsFilesMayStartWithAByteOrderMark: some editors write one, and it is no part of the
// first line.
func TestSettingsFilesMayStartWithAByteOrderMark(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("COOP_CONF", writeMainConf(t, "\ufeffCOOP_CPUS=2\r\nCOOP_MEMORY=4g\r\n"))
	if cfg := mustLoad(t); cfg.CPUs != "2" || cfg.Memory != "4g" {
		t.Errorf("cpus = %q, memory = %q; want 2 and 4g", cfg.CPUs, cfg.Memory)
	}
	c := &Config{ConfigDir: t.TempDir()}
	if err := os.WriteFile(c.DefaultsFile(), []byte("\ufeffclaude=work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := loadDefaultsFile(c.DefaultsFile()); err != nil || m["claude"] != "work" {
		t.Errorf("defaults = %v, want claude=work", m)
	}
}

func TestInvalidFileValueIsNotHiddenByEnvironment(t *testing.T) {
	for _, key := range []string{"COOP_HOMES", "COOP_ALLOW_CASE_EXPOSED_SECRETS"} {
		t.Run(key, func(t *testing.T) {
			clearAgentEnv(t)
			path := writeMainConf(t, key+"=flase\n")
			t.Setenv("COOP_CONF", path)
			t.Setenv(key, "true")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), path+":1") {
				t.Fatalf("invalid overridden file value error = %v", err)
			}
		})
	}
}

func TestTypedConfigValuesFromEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, key, value string
		check            func(*Config) bool
	}{
		{"boolean true", "COOP_HOMES", " YeS ", func(c *Config) bool { return c.Homes }},
		{"boolean false", "COOP_HOMES", " OFF ", func(c *Config) bool { return !c.Homes }},
		{"ACP warm false", "COOP_ACP_WARM", " no ", func(c *Config) bool { return !c.ACPWarm }},
		{"spinner true", "COOP_SPINNER", " ON ", func(*Config) bool { return true }},
		{"carry tokens", "COOP_ACP_CARRY_TOKENS", " 42 ", func(c *Config) bool { return c.ACPCarryTokens == 42 }},
		{"pids empty", "COOP_PIDS", "", func(c *Config) bool { return c.Pids == "" }},
		{"pids zero", "COOP_PIDS", "0", func(c *Config) bool { return c.Pids == "0" }},
		{"pids off", "COOP_PIDS", " Unlimited ", func(c *Config) bool { return c.Pids == "unlimited" }},
		{"pids cap", "COOP_PIDS", " 42 ", func(c *Config) bool { return c.Pids == "42" }},
		{"memory unset", "COOP_MEMORY", "", func(c *Config) bool { return c.Memory == "" }},
		{"memory megabytes", "COOP_MEMORY", " 512m ", func(c *Config) bool { return c.Memory == "512m" }},
		{"memory fraction", "COOP_MEMORY", "1.5G", func(c *Config) bool { return c.Memory == "1.5G" }},
		{"memory long unit", "COOP_MEMORY", "4GiB", func(c *Config) bool { return c.Memory == "4GiB" }},
		{"memory bytes", "COOP_MEMORY", "1073741824", func(c *Config) bool { return c.Memory == "1073741824" }},
		{"memory off", "COOP_MEMORY", "0", func(c *Config) bool { return c.Memory == "0" }},
		{"cpus whole", "COOP_CPUS", "2", func(c *Config) bool { return c.CPUs == "2" }},
		{"cpus fraction", "COOP_CPUS", " 0.5 ", func(c *Config) bool { return c.CPUs == "0.5" }},
		{"cpus leading point", "COOP_CPUS", ".5", func(c *Config) bool { return c.CPUs == ".5" }},
		{"cpus a job's ceiling", "COOP_CPUS", "1.500", func(c *Config) bool { return c.CPUs == "1.500" }},
		{"workdir", "COOP_WORKDIR", "/work", func(c *Config) bool { return c.Workdir == "/work" }},
		{"home in box", "COOP_HOME_IN_BOX", "/home/agent", func(c *Config) bool { return c.HomeInBox == "/home/agent" }},
		{"timeout unlimited", "COOP_CONSULT_TIMEOUT", "0", func(c *Config) bool { return c.ConsultTimeout == "" }},
		{"timeout bounded minimum", "COOP_CONSULT_TIMEOUT", "1", func(c *Config) bool { return c.ConsultTimeout == "1" }},
		{"timeout bounded", "COOP_CONSULT_TIMEOUT", " 86400 ", func(c *Config) bool { return c.ConsultTimeout == "86400" }},
		{"egress", "COOP_EGRESS", " offline ", func(c *Config) bool { return c.Egress == "none" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearAgentEnv(t)
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv(tc.key, tc.value)
			cfg := mustLoad(t)
			if !tc.check(cfg) {
				t.Fatalf("%s=%q produced %+v", tc.key, tc.value, cfg)
			}
		})
	}
}

func TestTypedConfigValuesFromFile(t *testing.T) {
	clearAgentEnv(t)
	path := writeMainConf(t, strings.Join([]string{
		"COOP_HOMES=no",
		"COOP_NO_UPDATE_CHECK=YES",
		"COOP_ACP_CARRY_TOKENS=42",
		"COOP_PIDS=0",
		"COOP_MEMORY=4g",
		"COOP_CPUS=1.5",
		"COOP_WORKDIR=/work",
		"COOP_CONSULT_TIMEOUT=10",
		"COOP_EGRESS=offline",
		"",
	}, "\n"))
	t.Setenv("COOP_CONF", path)
	cfg := mustLoad(t)
	if cfg.Homes || !cfg.NoUpdateCheck || cfg.ACPCarryTokens != 42 || cfg.Pids != "0" || cfg.Memory != "4g" ||
		cfg.CPUs != "1.5" || cfg.Workdir != "/work" || cfg.ConsultTimeout != "10" || cfg.Egress != "none" {
		t.Fatalf("typed file config = %+v", cfg)
	}
}

func TestParseBoolVocabulary(t *testing.T) {
	for _, value := range []string{"1", "true", "yes", "on", " TRUE ", "YeS"} {
		if got, err := parseBool(value); err != nil || !got {
			t.Errorf("parseBool(%q) = %v, %v; want true", value, got, err)
		}
	}
	for _, value := range []string{"0", "false", "no", "off", " FALSE ", "OfF"} {
		if got, err := parseBool(value); err != nil || got {
			t.Errorf("parseBool(%q) = %v, %v; want false", value, got, err)
		}
	}
	for _, value := range []string{"", "flase", "enabled", "2"} {
		if _, err := parseBool(value); err == nil {
			t.Errorf("parseBool(%q) accepted an invalid value", value)
		}
	}
}

func TestInvalidTypedConfigValues(t *testing.T) {
	overflow := strconv.Itoa(math.MaxInt/4 + 1)
	for _, tc := range []struct {
		key, value string
	}{
		{"COOP_HOMES", "flase"},
		{"COOP_NO_UPDATE_CHECK", "ture"},
		{"COOP_STREAM_TRACE", ""},
		{"COOP_ACP_WARM", "sometimes"},
		{"COOP_SPINNER", "sometimes"},
		{"COOP_ACP_CARRY_TOKENS", "0"},
		{"COOP_ACP_CARRY_TOKENS", "-1"},
		{"COOP_ACP_CARRY_TOKENS", "lots"},
		{"COOP_ACP_CARRY_TOKENS", overflow},
		{"COOP_PIDS", "-1"},
		{"COOP_PIDS", "many"},
		// Docker refuses these only once the box is being created, after "Starting".
		{"COOP_MEMORY", "lots"},
		{"COOP_MEMORY", "9999p"},
		{"COOP_MEMORY", ".1b"},
		{"COOP_MEMORY", "-1g"},
		{"COOP_MEMORY", "4gg"},
		{"COOP_MEMORY", "4ki"},
		{"COOP_MEMORY", "1.2.3g"},
		{"COOP_CPUS", "many"},
		{"COOP_CPUS", "9223372036.854775808"},
		{"COOP_CPUS", "-1"},
		{"COOP_CPUS", "1/2"},
		{"COOP_CPUS", "0.0000000001"},
		{"COOP_WORKDIR", "relative"},
		{"COOP_HOME_IN_BOX", "home/node"},
		{"COOP_CONSULT_TIMEOUT", ""},
		{"COOP_CONSULT_TIMEOUT", "-1"},
		{"COOP_CONSULT_TIMEOUT", "86401"},
		{"COOP_CONSULT_TIMEOUT", "1.5"},
		{"COOP_EGRESS", "None"},
	} {
		for _, source := range []string{"environment", "file"} {
			t.Run(tc.key+"_"+tc.value+"_"+source, func(t *testing.T) {
				clearAgentEnv(t)
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				if source == "environment" {
					t.Setenv(tc.key, tc.value)
				} else {
					path := writeMainConf(t, tc.key+"="+tc.value+"\n")
					t.Setenv("COOP_CONF", path)
				}
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), tc.key) {
					t.Fatalf("Load %s %s=%q error = %v", source, tc.key, tc.value, err)
				}
			})
		}
	}
}

func TestGlobalPresetsDir(t *testing.T) {
	clearAgentEnv(t)
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)

	// Default: <BoxHome>/presets = <XDG_CONFIG_HOME>/coop/presets.
	want := filepath.Join(home, "coop", "presets")
	if got := mustLoad(t).GlobalPresetsDir(); got != want {
		t.Errorf("default GlobalPresetsDir = %q, want %q", got, want)
	}

	// Conf file overrides the default.
	conf := filepath.Join(t.TempDir(), "coop.conf")
	os.WriteFile(conf, []byte("COOP_PRESETS_DIR=/from/conf/presets\n"), 0o644)
	t.Setenv("COOP_CONF", conf)
	if got := mustLoad(t).GlobalPresetsDir(); got != "/from/conf/presets" {
		t.Errorf("conf GlobalPresetsDir = %q, want /from/conf/presets", got)
	}

	// Environment beats the conf file.
	t.Setenv("COOP_PRESETS_DIR", "/from/env/presets")
	if got := mustLoad(t).GlobalPresetsDir(); got != "/from/env/presets" {
		t.Errorf("env GlobalPresetsDir = %q, want /from/env/presets", got)
	}
}

func TestCmd(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	conf := filepath.Join(t.TempDir(), "coop.conf")
	os.WriteFile(conf, []byte("COOP_FOO_CMD=foo --from-conf\n"), 0o644)
	t.Setenv("COOP_CONF", conf)
	c := mustLoad(t)

	// default → split into words
	if got := c.Cmd("COOP_BAR_CMD", "bar --baz"); !slices.Equal(got, []string{"bar", "--baz"}) {
		t.Errorf("default: Cmd = %v", got)
	}
	// conf file → split
	if got := c.Cmd("COOP_FOO_CMD", "ignored"); !slices.Equal(got, []string{"foo", "--from-conf"}) {
		t.Errorf("conf: Cmd = %v", got)
	}
	// env beats conf
	t.Setenv("COOP_FOO_CMD", "foo --from-env")
	if got := mustLoad(t).Cmd("COOP_FOO_CMD", "ignored"); !slices.Equal(got, []string{"foo", "--from-env"}) {
		t.Errorf("env: Cmd = %v", got)
	}
}

func TestShellSplit(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"   ", nil},
		{"bar --baz", []string{"bar", "--baz"}},
		{`bash -lc "npm test && npm run lint"`, []string{"bash", "-lc", "npm test && npm run lint"}},
		{`bash -lc 'a b'`, []string{"bash", "-lc", "a b"}},
		{`a\ b`, []string{"a b"}}, // escaped space joins a word
		{`a "b c" d`, []string{"a", "b c", "d"}},
		{`"a""b"`, []string{"ab"}},       // adjacent quotes concatenate
		{`''`, []string{""}},             // an empty quoted arg survives
		{`a "b c`, []string{"a", "b c"}}, // unterminated quote runs to the end
		{`trail\`, []string{`trail\`}},   // a trailing backslash is literal
	}
	for _, c := range cases {
		if got := shellSplit(c.in); !slices.Equal(got, c.want) {
			t.Errorf("shellSplit(%q) = %#v, want %#v", c.in, got, c.want)
		}
	}
}

// Command-like settings honor shell quoting through both the environment and the conf
// file, with the environment winning — so a gate like `bash -lc "a && b"` parses as
// three args, not five.
func TestCommandQuoting(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	conf := filepath.Join(t.TempDir(), "coop.conf")
	os.WriteFile(conf, []byte(`COOP_GATE=bash -lc "make check"`+"\n"), 0o644)
	t.Setenv("COOP_CONF", conf)

	if got := mustLoad(t).Gate; !slices.Equal(got, []string{"bash", "-lc", "make check"}) {
		t.Errorf("conf gate = %#v", got)
	}
	t.Setenv("COOP_GATE", `bash -lc "npm test && npm run lint"`)
	if got := mustLoad(t).Gate; !slices.Equal(got, []string{"bash", "-lc", "npm test && npm run lint"}) {
		t.Errorf("env gate = %#v", got)
	}
}

func TestAgentProfileResolution(t *testing.T) {
	dir := t.TempDir()
	c := &Config{ConfigDir: dir}
	claudeDir := filepath.Join(dir, "claude")

	// Every profile — "default" included — resolves under profiles/, never the agent dir itself.
	if got, want := c.AgentProfileDir("claude", "default"), filepath.Join(claudeDir, "profiles", "default"); got != want {
		t.Errorf("default = %q, want %q", got, want)
	}
	if got, want := c.AgentDir("claude"), filepath.Join(claudeDir, "profiles", "default"); got != want {
		t.Errorf("AgentDir = %q, want %q", got, want)
	}
	if got, want := c.AgentProfileDir("claude", "work"), filepath.Join(claudeDir, "profiles", "work"); got != want {
		t.Errorf("named profile = %q, want %q", got, want)
	}

	// SetActiveProfile changes what AgentDir resolves to; empty resets to default.
	c.SetActiveProfile("claude", "work")
	if got, want := c.AgentDir("claude"), filepath.Join(claudeDir, "profiles", "work"); got != want {
		t.Errorf("AgentDir after SetActiveProfile = %q, want %q", got, want)
	}
	c.SetActiveProfile("claude", "")
	if got, want := c.AgentDir("claude"), filepath.Join(claudeDir, "profiles", "default"); got != want {
		t.Errorf("AgentDir after reset = %q, want %q", got, want)
	}
}

func TestProfilesListing(t *testing.T) {
	dir := t.TempDir()
	c := &Config{ConfigDir: dir}

	// Never used → no profiles.
	if got, err := c.Profiles("codex"); got != nil || err != nil {
		t.Errorf("unused agent Profiles = %v, %v; want nil, nil", got, err)
	}
	// A bare agent dir with no profiles/ reports nothing — there's no "default" until the
	// profiles/ dir exists.
	if err := os.MkdirAll(filepath.Join(dir, "codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Profiles("codex"); got != nil || err != nil {
		t.Errorf("bare agent dir (no profiles/) Profiles = %v, %v; want nil, nil", got, err)
	}
	// The profiles/ subdirs are the profile names.
	for _, p := range []string{"default", "work", "personal"} {
		if err := os.MkdirAll(filepath.Join(dir, "codex", "profiles", p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.Profiles("codex")
	slices.Sort(got)
	if err != nil || !slices.Equal(got, []string{"default", "personal", "work"}) {
		t.Errorf("Profiles = %v, %v", got, err)
	}
	// A profiles/ that exists but cannot be listed is an error, never "no profiles".
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory regardless of its mode")
	}
	profiles := filepath.Join(dir, "codex", "profiles")
	if err := os.Chmod(profiles, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(profiles, 0o755) })
	if got, err := c.Profiles("codex"); err == nil {
		t.Errorf("unreadable profiles/ listed %v with no error", got)
	}
}

// TestCloneSharesNoMapOrSlice: a caller that changes one run's settings must not change another holder's.
func TestCloneSharesNoMapOrSlice(t *testing.T) {
	c := &Config{}
	v := reflect.ValueOf(c).Elem()
	shareable := map[reflect.Kind]int{}
	for i := range v.NumField() {
		f := v.Field(i)
		var value reflect.Value
		switch f.Kind() {
		case reflect.Map:
			value = reflect.MakeMap(f.Type())
		case reflect.Slice:
			value = reflect.MakeSlice(f.Type(), 1, 1)
		default:
			continue
		}
		shareable[f.Kind()]++
		// Some fields are unexported, so set them through their address.
		reflect.NewAt(f.Type(), f.Addr().UnsafePointer()).Elem().Set(value)
	}
	if shareable[reflect.Map] == 0 || shareable[reflect.Slice] == 0 {
		t.Fatalf("Config has %v fields that can be shared; this test checks too little", shareable)
	}
	copied := reflect.ValueOf(c.Clone()).Elem()
	for i := range v.NumField() {
		if kind := v.Field(i).Kind(); (kind == reflect.Map || kind == reflect.Slice) && v.Field(i).UnsafePointer() == copied.Field(i).UnsafePointer() {
			t.Errorf("Clone shares %s with the original", v.Type().Field(i).Name)
		}
	}

	c = &Config{}
	c.SetActiveFast("claude", false)
	c.Clone().SetActiveFast("claude", true)
	if c.FastFor("claude") {
		t.Error("fast mode set on a clone reached the original")
	}
}

func TestDefaultProfileMark(t *testing.T) {
	dir := t.TempDir()
	c := &Config{ConfigDir: dir}

	// No mark → the built-in default, for both the getter and AgentDir resolution.
	if got := c.DefaultProfileOf("claude"); got != DefaultProfile {
		t.Errorf("unmarked default = %q, want %q", got, DefaultProfile)
	}
	// Mark a profile → it becomes the default and AgentDir resolves to it.
	if err := c.SetDefaultProfile("claude", "personal"); err != nil {
		t.Fatal(err)
	}
	if got := c.DefaultProfileOf("claude"); got != "personal" {
		t.Errorf("marked default = %q, want personal", got)
	}
	if got, want := c.AgentDir("claude"), c.AgentProfileDir("claude", "personal"); got != want {
		t.Errorf("AgentDir = %q, want the marked default's dir %q", got, want)
	}
	// A per-run override (a --credential login, or the loop's rotation) still wins.
	c.SetActiveProfile("claude", "work")
	if got, want := c.AgentDir("claude"), c.AgentProfileDir("claude", "work"); got != want {
		t.Errorf("AgentDir = %q, want the override's dir %q", got, want)
	}
	// The mark is persisted to DefaultsFile (read back by a fresh load).
	if m, err := loadDefaultsFile(c.DefaultsFile()); err != nil || m["claude"] != "personal" {
		t.Errorf("DefaultsFile not persisted: %v", m)
	}
}

// TestSetDefaultProfileKeepsTheRestOfTheFile: marking one agent's default leaves every other line of
// a file people edit by hand as it was.
func TestSetDefaultProfileKeepsTheRestOfTheFile(t *testing.T) {
	c := &Config{ConfigDir: t.TempDir()}
	const before = "# which account each agent uses\nexport codex='team'\nclaude=old # not a comment\n\nfuture-setting: kept\nclaude=home\nfoo=bar"
	const want = "# which account each agent uses\nexport codex='team'\nclaude=work\n\nfuture-setting: kept\nfoo=bar\n"
	if err := os.WriteFile(c.DefaultsFile(), []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.SetDefaultProfile("claude", "work"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(c.DefaultsFile()); err != nil || string(got) != want {
		t.Errorf("defaults = %q, %v; want %q", got, err, want)
	}
	if err := c.SetDefaultProfile("bar", "new"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(c.DefaultsFile()); err != nil || string(got) != want+"bar=new\n" {
		t.Errorf("defaults = %q, %v; want the new agent added at the end", got, err)
	}
}

// TestSetDefaultProfileRefusesAnUnreadableFile: a file co:op cannot read holds other agents'
// defaults, so writing one agent's mark over it would lose theirs.
func TestSetDefaultProfileRefusesAnUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	c := &Config{ConfigDir: t.TempDir()}
	if err := os.WriteFile(c.DefaultsFile(), []byte("codex=team\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(c.DefaultsFile(), 0); err != nil {
		t.Fatal(err)
	}
	if err := c.SetDefaultProfile("claude", "work"); err == nil || !strings.Contains(err.Error(), c.DefaultsFile()) {
		t.Errorf("SetDefaultProfile = %v, want a refusal that names the file", err)
	}
	if got := c.DefaultProfileOf("claude"); got != DefaultProfile {
		t.Errorf("in-memory default = %q after a refused write", got)
	}
	if err := os.Chmod(c.DefaultsFile(), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(c.DefaultsFile()); err != nil || string(got) != "codex=team\n" {
		t.Errorf("defaults = %q, %v; want codex's mark kept", got, err)
	}
}

// TestWithLockFailsClosed: an unusable lock refuses the mutation instead of running it unlocked.
// A directory sitting where <path>.lock belongs is the deterministic stand-in for "the lock file
// can't be opened".
func TestWithLockFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "defaults")
	if err := os.Mkdir(path+".lock", 0o700); err != nil {
		t.Fatal(err)
	}

	ran := false
	err := WithLock(path, func() error { ran = true; return nil })
	if err == nil {
		t.Fatal("WithLock with an unopenable lock = nil, want an error")
	}
	if ran {
		t.Error("WithLock ran the mutation without holding the lock")
	}
	if !strings.Contains(err.Error(), path+".lock") {
		t.Errorf("error %q does not name the lock path %q", err, path+".lock")
	}
}

// TestWithLockRuns: the healthy path still runs fn, releases the lock afterward, and hands the
// caller fn's own error untouched.
func TestWithLockRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "defaults")
	ran := 0
	if err := WithLock(path, func() error { ran++; return nil }); err != nil {
		t.Fatalf("WithLock: %v", err)
	}
	// The lock was released, so a second call takes it again — and fn's error comes back as-is.
	want := errors.New("mutation failed")
	if err := WithLock(path, func() error { ran++; return want }); !errors.Is(err, want) {
		t.Errorf("WithLock error = %v, want %v", err, want)
	}
	if ran != 2 {
		t.Errorf("fn ran %d times, want 2", ran)
	}
}

// TestSetDefaultProfileFailsClosed: the credential-pointer writer surfaces a lock failure and
// changes nothing — a mark applied in memory but not on disk (or vice versa) would silently move
// which account the next run signs in with.
func TestSetDefaultProfileFailsClosed(t *testing.T) {
	dir := t.TempDir()
	c := &Config{ConfigDir: dir}
	if err := os.Mkdir(c.DefaultsFile()+".lock", 0o700); err != nil {
		t.Fatal(err)
	}

	if err := c.SetDefaultProfile("claude", "personal"); err == nil {
		t.Fatal("SetDefaultProfile with an unusable lock = nil, want an error")
	}
	if got := c.DefaultProfileOf("claude"); got != DefaultProfile {
		t.Errorf("in-memory default = %q, want it left at %q", got, DefaultProfile)
	}
	if _, err := os.Stat(c.DefaultsFile()); !os.IsNotExist(err) {
		t.Errorf("defaults file after a refused write: stat err = %v, want not-exist", err)
	}
}

// TestWriteFileAtomic: the replacement lands whole and leaves no temp file behind for a reader
// (or a later `ls` of the config dir) to trip over.
func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "defaults")

	if err := WriteFileAtomic(path, []byte("claude=personal\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("claude=work\n")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "claude=work\n" {
		t.Errorf("content = %q, want the last write", got)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, err = %v; want 0600", info, err)
	}
	if names := dirNames(t, dir); !slices.Equal(names, []string{"defaults"}) {
		t.Errorf("dir = %v, want only the target file (no leftover temps)", names)
	}
}

func TestWriteFileAtomicModePreservesExistingModeAndRejectsLinks(t *testing.T) {
	dir := t.TempDir()
	fresh := filepath.Join(dir, "fresh-settings.json")
	if err := WriteFileAtomicMode(fresh, []byte("fresh\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(fresh); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("new file mode = %v, err = %v; want requested 0640", info, err)
	}

	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte("before\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomicMode(path, []byte("after\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("replacement mode = %v, err = %v; want preserved 0640", info, err)
	}

	target := filepath.Join(dir, "outside")
	link := filepath.Join(dir, "linked-settings.json")
	if err := os.WriteFile(target, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomicMode(link, []byte("replace\n"), 0o600); err == nil {
		t.Fatal("atomic replacement unexpectedly accepted a symbolic link")
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "keep\n" {
		t.Fatalf("link target = %q, %v; want unchanged", got, err)
	}
}

// TestWriteFileAtomicConcurrent: a UNIQUE temp name per writer means concurrent writers can't
// clobber each other mid-write — every write succeeds, the survivor is one whole payload (never a
// blend of two), and nothing is left over.
func TestWriteFileAtomicConcurrent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "defaults")

	const writers = 8
	payloads := make([]string, writers)
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		payloads[i] = fmt.Sprintf("claude=account-%d\n", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = WriteFileAtomic(path, []byte(payloads[i]))
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("writer %d: %v", i, err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(payloads, string(got)) {
		t.Errorf("content = %q, want exactly one writer's payload", got)
	}
	if names := dirNames(t, dir); !slices.Equal(names, []string{"defaults"}) {
		t.Errorf("dir = %v, want only the target file (no leftover temps)", names)
	}
}

// dirNames is the sorted list of entries in dir — how the write tests assert that no temp file
// survived.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

// TestEffortResolution: EffortFor's precedence mirrors ModelFor — an explicit target /effort
// beats the rotation target, which beats the agent-wide COOP_<AGENT>_MODEL's /effort;
// clearing falls through.
func TestEffortResolution(t *testing.T) {
	clearAgentEnv(t)
	c := &Config{ConfigDir: t.TempDir()}

	if got := c.EffortFor("claude"); got != "" {
		t.Errorf("EffortFor with nothing set = %q, want \"\"", got)
	}
	// One var carries both axes: COOP_CLAUDE_MODEL=model/effort seeds the effort default too.
	t.Setenv("COOP_CLAUDE_MODEL", "sonnet/low")
	if got := c.EffortFor("claude"); got != "low" {
		t.Errorf("EffortFor with env model/effort = %q, want low", got)
	}
	if got := c.ModelFor("claude"); got != "sonnet" {
		t.Errorf("same var seeds the model: ModelFor = %q, want sonnet", got)
	}
	c.SetTargetEffort("claude", "high")
	if got := c.EffortFor("claude"); got != "high" {
		t.Errorf("EffortFor with target = %q, want high", got)
	}
	c.SetActiveEffort("claude", "xhigh")
	if got := c.EffortFor("claude"); got != "xhigh" {
		t.Errorf("EffortFor with active selection = %q, want xhigh", got)
	}
	c.SetActiveEffort("claude", "") // clearing the top tier falls back to the rotation target
	if got := c.EffortFor("claude"); got != "high" {
		t.Errorf("EffortFor after clearing selection = %q, want high", got)
	}
	c.SetTargetEffort("claude", "")
	if got := c.EffortFor("claude"); got != "low" {
		t.Errorf("EffortFor after clearing target = %q, want low", got)
	}
}

func TestTasksFiles(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// Default is EMPTY: the queue set is derived downstream (taskQueues → .agent/project.yaml, else
	// .agent/tasks), so a monorepo needn't hand-maintain COOP_TASKS. An explicit COOP_TASKS overrides.
	if got := mustLoad(t).TasksFiles; len(got) != 0 {
		t.Errorf("default TasksFiles = %v, want [] (derived downstream)", got)
	}
	t.Setenv("COOP_TASKS", "portal/.agent/tasks runner/.agent/tasks")
	if got := mustLoad(t).TasksFiles; !slices.Equal(got, []string{"portal/.agent/tasks", "runner/.agent/tasks"}) {
		t.Errorf("COOP_TASKS list = %v", got)
	}
}

func TestParseEgress(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"open", "open", false},
		{"filtered", "filtered", false},
		{"offline", "none", false}, // the person's word; the rest of coop keeps the internal none
		{" open ", "open", false},
		{"\toffline\n", "none", false},
		{"none", "", true}, // the internal spelling is not an alias
		{"Offline", "", true},
		{"Filtered", "", true},
		{"off", "", true},
		{"", "", true},
	} {
		got, err := parseEgress(tc.in)
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("parseEgress(%q) = (%q,%v), want (%q, err=%v)", tc.in, got, err, tc.want, tc.wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), "offline") {
			t.Errorf("parseEgress(%q) refusal %q does not name offline", tc.in, err)
		}
	}
}

// With COOP_EGRESS unset the box is filtered, the built-in default network admission resolves to
// as well, and the value is nobody's choice: a project file may still decide it.
func TestUnsetEgressIsTheFilteredDefault(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := mustLoad(t)
	if c.Egress != "filtered" || c.Explicit("COOP_EGRESS") {
		t.Fatalf("unset COOP_EGRESS = %q (explicit %v), want the filtered default", c.Egress, c.Explicit("COOP_EGRESS"))
	}
}

func TestLoadRejectsInvalidEgress(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("COOP_EGRESS", "Offline") // a typo of "offline"
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "COOP_EGRESS") {
		t.Fatalf("Load typo'd COOP_EGRESS error = %v, want a named error", err)
	}
	t.Setenv("COOP_EGRESS", "none") // the internal spelling: refused, and the refusal names offline
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "COOP_EGRESS") || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("Load COOP_EGRESS=none error = %v, want a refusal naming offline", err)
	}
	t.Setenv("COOP_EGRESS", "open")
	if c := mustLoad(t); c.Egress != "open" {
		t.Errorf("open: Egress=%q, want open", c.Egress)
	}
}

// ModelFor resolves through three tiers, most specific first: an explicit per-run choice, the
// rotation target's model, then COOP_<AGENT>_MODEL. The model is
// its own axis — never a credential property.
func TestModelForTiers(t *testing.T) {
	clearAgentEnv(t)
	dir := t.TempDir()
	c := &Config{ConfigDir: dir}
	if got := c.ModelFor("claude"); got != "" {
		t.Fatalf("empty model tiers=%q", got)
	}
	t.Setenv("COOP_CLAUDE_MODEL", "env-model")

	if got := c.ModelFor("claude"); got != "env-model" {
		t.Errorf("env is the floor: got %q", got)
	}
	c.SetTargetModel("claude", "target")
	if got := c.ModelFor("claude"); got != "target" {
		t.Errorf("target beats env: got %q", got)
	}
	c.SetActiveModel("claude", "explicit")
	if got := c.ModelFor("claude"); got != "explicit" {
		t.Errorf("explicit beats target: got %q", got)
	}
	// Clearing each tier falls through to the next.
	c.SetActiveModel("claude", "")
	if got := c.ModelFor("claude"); got != "target" {
		t.Errorf("cleared selection falls to target: got %q", got)
	}
	c.SetTargetModel("claude", "")
	if got := c.ModelFor("claude"); got != "env-model" {
		t.Errorf("cleared target falls to env: got %q", got)
	}
}

func TestSetEgressMarksThePostureExplicit(t *testing.T) {
	var c Config
	c.SetEgress("filtered")
	if c.Egress != "filtered" || !c.Explicit("COOP_EGRESS") {
		t.Fatalf("SetEgress left Egress=%q explicit=%v", c.Egress, c.Explicit("COOP_EGRESS"))
	}
}

// A session-service child reads the account authority's defaults file. A pin must hold there too, or
// a default marked since the session started decides what its credentials may do.
func TestPinnedDefaultHoldsInTheNativeAuthority(t *testing.T) {
	authority := t.TempDir()
	if err := (&Config{ConfigDir: authority}).SetDefaultProfile("claude", "personal"); err != nil {
		t.Fatal(err)
	}
	if err := (&Config{ConfigDir: authority}).SetDefaultProfile("codex", "marked"); err != nil {
		t.Fatal(err)
	}
	c, err := (&Config{ConfigDir: t.TempDir()}).WithNativeAuthorityRoot(authority)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.NativeAuthorityConfig().DefaultProfileOf("claude"); got != "personal" {
		t.Fatalf("unpinned authority default = %q, want the file's personal", got)
	}
	c.PinDefaultProfile("claude", "admitted")
	for name, cfg := range map[string]*Config{"direct": c.NativeAuthorityConfig(), "cloned": c.Clone().NativeAuthorityConfig()} {
		if got := cfg.DefaultProfileOf("claude"); got != "admitted" {
			t.Errorf("%s: pinned default = %q, want admitted", name, got)
		}
		if got := cfg.DefaultProfileOf("codex"); got != "marked" {
			t.Errorf("%s: another provider's default = %q, want the file's marked", name, got)
		}
	}
	c.Clone().PinDefaultProfile("codex", "only-the-clone")
	if got := c.NativeAuthorityConfig().DefaultProfileOf("codex"); got != "marked" {
		t.Errorf("a clone's pin reached the original: %q", got)
	}
	if got, err := loadDefaultsFile((&Config{ConfigDir: authority}).DefaultsFile()); err != nil || got["claude"] != "personal" {
		t.Fatalf("the pin reached the file: %v, %v", got, err)
	}
}

// A defaults file that is there but cannot be read stops the command: read as empty, it would run
// the agent on the account named "default" instead of the marked one.
func TestUnreadableDefaultsFileIsRefused(t *testing.T) {
	refused := func(t *testing.T, path string, err error) {
		t.Helper()
		var failure *Failure
		if !errors.As(err, &failure) || failure.Where != path || !strings.Contains(failure.Action, "default account") {
			t.Fatalf("err = %#v, want a settings failure for %s", err, path)
		}
	}
	t.Run("own file", func(t *testing.T) {
		clearAgentEnv(t)
		home := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", home)
		c := &Config{ConfigDir: filepath.Join(home, "coop", "agents")}
		if err := c.SetDefaultProfile("claude", "work"); err != nil {
			t.Fatal(err)
		}
		// Load makes the file owner-readable first, so only a rule its mode does not show, as a sync
		// client or macOS privacy control applies, still stops the read.
		if out, err := exec.Command("chmod", "+a", "everyone deny read", c.DefaultsFile()).CombinedOutput(); err != nil {
			t.Skipf("no access rules here: %v: %s", err, out)
		}
		_, err := Load()
		refused(t, c.DefaultsFile(), err)
	})
	t.Run("account authority", func(t *testing.T) {
		clearAgentEnv(t)
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		authority := &Config{ConfigDir: t.TempDir()}
		if err := os.Mkdir(authority.DefaultsFile(), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := (&Config{ConfigDir: t.TempDir()}).WithNativeAuthorityRoot(authority.ConfigDir)
		refused(t, authority.DefaultsFile(), err)
		t.Setenv("COOP_NATIVE_AUTHORITY_DIR", authority.ConfigDir)
		_, err = Load()
		refused(t, authority.DefaultsFile(), err)
	})
	t.Run("account authority later", func(t *testing.T) {
		authority := &Config{ConfigDir: t.TempDir()}
		own := &Config{ConfigDir: t.TempDir()}
		own.PinDefaultProfile("codex", "admitted")
		own.defaultProfiles["claude"] = "work"
		c, err := own.WithNativeAuthorityRoot(authority.ConfigDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(authority.DefaultsFile(), 0o700); err != nil {
			t.Fatal(err)
		}
		if got := c.NativeAuthorityConfig(); got.DefaultProfileOf("claude") != "work" || got.DefaultProfileOf("codex") != "admitted" {
			t.Errorf("defaults = %v, want the marks this process holds", got.defaultProfiles)
		}
	})
}

// LoadReadable goes without the broken file alone: a check that also dropped the good one would test
// another runtime and another network access than the person's runs use.
func TestLoadReadableKeepsTheOtherFile(t *testing.T) {
	clearAgentEnv(t)
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	confPath := filepath.Join(home, "coop", "coop.conf")
	c := &Config{ConfigDir: filepath.Join(home, "coop", "agents")}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SetDefaultProfile("claude", "work"); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"not a setting\n", "COOP_PIDS=many\n"} {
		write(confPath, body)
		got, unread, err := LoadReadable()
		if err != nil || !slices.Equal(unread, []string{confPath}) || got.DefaultProfileOf("claude") != "work" {
			t.Fatalf("with coop.conf %q: %+v without %q, %v; want the marked account", body, got, unread, err)
		}
	}
	write(confPath, "COOP_RUNTIME=podman\nCOOP_EGRESS=offline\n")
	if err := errors.Join(os.Remove(c.DefaultsFile()), os.Mkdir(c.DefaultsFile(), 0o700)); err != nil {
		t.Fatal(err)
	}
	got, unread, err := LoadReadable()
	if err != nil || !slices.Equal(unread, []string{c.DefaultsFile()}) || got.RuntimeName != "podman" || got.Egress != "none" || !got.Explicit("COOP_EGRESS") {
		t.Fatalf("with broken defaults: %+v without %q, %v; want coop.conf's values", got, unread, err)
	}
	t.Setenv("COOP_PIDS", "many")
	if _, _, err := LoadReadable(); err == nil {
		t.Error("a bad environment setting was accepted")
	}
}

func TestSyncServiceFollowsLinks(t *testing.T) {
	root := t.TempDir()
	synced := filepath.Join(root, "Dropbox", "Backup", ".config")
	if err := os.MkdirAll(synced, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "home-config")
	if err := os.Symlink(synced, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, want string }{
		{link, "Dropbox"},
		{filepath.Join(root, "Dropbox", "not-yet-made"), "Dropbox"},
		{"/Users/a/Library/Mobile Documents/com~apple~CloudDocs/coop", "iCloud Drive"},
		{"/Users/a/Library/CloudStorage/GoogleDrive-a@b.c/My Drive/coop", "Google Drive"},
		{"/Users/a/OneDrive - Work/coop", "OneDrive"},
		{filepath.Join(root, "plain"), ""},
		{"/Users/a/projects/dropboxer/coop", ""},
	} {
		if got := SyncService(tc.path); got != tc.want {
			t.Errorf("SyncService(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestRootDirHonorsCoopHome(t *testing.T) {
	home := filepath.Join(os.TempDir(), "coop-home-test")
	t.Setenv("COOP_HOME", home)
	if got, err := RootDir(); err != nil || got != home {
		t.Errorf("RootDir = (%q, %v), want %q", got, err, home)
	}
	t.Setenv("COOP_HOME", "relative/path")
	if _, err := RootDir(); err == nil {
		t.Error("a relative COOP_HOME was accepted")
	}
}

// Every setting that names one of Coop's own folders or files on this machine needs an absolute
// path: a relative one would follow the working folder, usually a repository a box mounts, and put
// accounts or settings inside it. Load refuses it before it touches anything, by name.
func TestLoadRefusesRelativeHostPaths(t *testing.T) {
	for _, key := range []string{"COOP_CONFIG_DIR", "COOP_MCP_FILE", "COOP_PRESETS_DIR", "COOP_CONF", "COOP_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		for _, value := range []string{"rel2", "~/coop", "./agents"} {
			t.Run(key+"="+value, func(t *testing.T) {
				clearAgentEnv(t)
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				work := t.TempDir()
				t.Chdir(work)
				t.Setenv(key, value)
				_, err := Load()
				want := fmt.Sprintf("%s must be an absolute path, not %q", key, value)
				if err == nil || err.Error() != want {
					t.Fatalf("Load error = %v, want %q", err, want)
				}
				if entries, _ := os.ReadDir(work); len(entries) != 0 {
					t.Errorf("Load wrote %d entries into the working folder, want none", len(entries))
				}
			})
		}
	}
	t.Run("an empty COOP_CONFIG_DIR is no folder", func(t *testing.T) {
		clearAgentEnv(t)
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("COOP_CONFIG_DIR", "")
		if _, err := Load(); err == nil || err.Error() != `COOP_CONFIG_DIR must be an absolute path, not ""` {
			t.Fatalf("Load error = %v, want the empty COOP_CONFIG_DIR refused", err)
		}
	})
	t.Run("an empty MCP file or presets folder means none", func(t *testing.T) {
		clearAgentEnv(t)
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("COOP_MCP_FILE", "")
		t.Setenv("COOP_PRESETS_DIR", "")
		if c := mustLoad(t); c.MCPFile != "" || c.GlobalPresetsDir() != "" {
			t.Errorf("MCPFile=%q GlobalPresetsDir=%q, want both empty", c.MCPFile, c.GlobalPresetsDir())
		}
	})
	t.Run("absolute paths load", func(t *testing.T) {
		clearAgentEnv(t)
		root := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", root)
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		t.Setenv("COOP_CONF", writeMainConf(t, ""))
		t.Setenv("COOP_CONFIG_DIR", filepath.Join(root, "agents"))
		t.Setenv("COOP_MCP_FILE", filepath.Join(root, "mcp.json"))
		t.Setenv("COOP_PRESETS_DIR", filepath.Join(root, "presets"))
		c := mustLoad(t)
		if c.ConfigDir != filepath.Join(root, "agents") || c.MCPFile != filepath.Join(root, "mcp.json") || c.GlobalPresetsDir() != filepath.Join(root, "presets") {
			t.Errorf("ConfigDir=%q MCPFile=%q GlobalPresetsDir=%q", c.ConfigDir, c.MCPFile, c.GlobalPresetsDir())
		}
	})
	// In coop.conf the refusal names the file and the line, and never the value.
	for _, key := range []string{"COOP_CONFIG_DIR", "COOP_MCP_FILE", "COOP_PRESETS_DIR"} {
		t.Run(key+" in coop.conf", func(t *testing.T) {
			clearAgentEnv(t)
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			path := writeMainConf(t, "COOP_PIDS=512\n"+key+"=~/coop\n")
			t.Setenv("COOP_CONF", path)
			_, err := Load()
			var failure *Failure
			if !errors.As(err, &failure) || failure.Where != path+":2" || failure.Problem != "Invalid value for "+key+"." || failure.Action != "Use an absolute path." {
				t.Fatalf("Load error = %#v, want %s:2 to name %s and ask for an absolute path", err, path, key)
			}
		})
	}
}

// An XDG_CONFIG_HOME that names a file makes coop.conf unreachable; the refusal names the folder
// on the path, not the settings file, as the thing to fix.
func TestSettingsUnderAFileBlameTheFolder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var failure *Failure
	if _, err := loadMainConf(filepath.Join(file, "coop", "coop.conf"), false); !errors.As(err, &failure) ||
		failure.Action != "A folder on this path is a file. Move that file, or set XDG_CONFIG_HOME to a folder." {
		t.Errorf("settings under a file = %v, want the folder named as the problem", err)
	}
	if _, err := loadMainConf(filepath.Join(t.TempDir(), "coop.conf"), true); !errors.As(err, &failure) ||
		failure.Action != "Fix that file, or point COOP_CONF somewhere else." {
		t.Errorf("missing explicit settings = %v, want the COOP_CONF advice", err)
	}
}

// Without a home folder there is no ~/.config, and the working folder must not stand in for it.
func TestConfigHomeNeedsAnAbsoluteHome(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	var failure *Failure
	if _, err := xdgConfigHome(); !errors.As(err, &failure) || failure.Headline != "Could not find your home folder" || failure.Problem != "HOME is not set." {
		t.Errorf("xdgConfigHome with no HOME = %v, want the settings refusal block", err)
	}
	t.Setenv("HOME", "relative")
	if _, err := xdgConfigHome(); err == nil || err.Error() != `HOME must be an absolute path, not "relative"` {
		t.Errorf("xdgConfigHome with a relative HOME = %v, want a refusal", err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got, err := xdgConfigHome(); err != nil || got != filepath.Join(home, ".config") {
		t.Errorf("xdgConfigHome = (%q, %v), want %q", got, err, filepath.Join(home, ".config"))
	}
}

// Git keeps only the shared settings, and an edited file is left alone.
func TestSettingsGitignoreKeepsOnlySharedSettings(t *testing.T) {
	home := t.TempDir()
	c := &Config{BoxHome: home}
	c.EnsureSettingsGitignore()
	repo := exec.Command("git", "-c", "core.hooksPath=/dev/null", "init", "-q", home)
	repo.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := repo.CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	ignored := func(path string) bool {
		cmd := exec.Command("git", "-C", home, "check-ignore", "-q", path)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		return cmd.Run() == nil
	}
	for _, path := range []string{"coop.conf", "usage-reports.json", "presets/review/preset.yaml", "agents/mcp.json", "agents/defaults", "agents/INSTRUCTIONS.md", ".gitignore"} {
		if ignored(path) {
			t.Errorf("%s is ignored, want it shared", path)
		}
	}
	for _, path := range []string{"agents/env", "agents/claude/credentials/work/token", "agents/acp-threads/a", "runfiles/x", "usage-cache/y", "image-use/z", "acp-trace-1.log"} {
		if !ignored(path) {
			t.Errorf("%s reached Git", path)
		}
	}
	file := filepath.Join(home, ".gitignore")
	if err := os.WriteFile(file, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.EnsureSettingsGitignore()
	if data, _ := os.ReadFile(file); string(data) != "mine\n" {
		t.Errorf("an edited .gitignore was replaced: %q", data)
	}
	gone := &Config{BoxHome: filepath.Join(home, "missing")}
	gone.EnsureSettingsGitignore()
	if _, err := os.Stat(gone.BoxHome); !os.IsNotExist(err) {
		t.Error("it created a settings folder")
	}
}

// A synced file comes back group- and world-readable; Coop makes it owner-only again. Anything
// another user could change stays as it is, for the caller to refuse.
func TestTightenReadable(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]struct {
		mode, want os.FileMode
	}{
		"synced":   {0o644, 0o600},
		"script":   {0o755, 0o700},
		"writable": {0o664, 0o664},
		"private":  {0o600, 0o600},
	}
	for name, tc := range cases {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, tc.mode); err != nil {
			t.Fatal(err)
		}
		tightenPath(t, path)
		if info, _ := os.Stat(path); info.Mode().Perm() != tc.want {
			t.Errorf("%s: %o, want %o", name, info.Mode().Perm(), tc.want)
		}
	}
	// The fixtures set their modes after creating them: a create takes the inherited umask (077 left
	// the linked file 0600 before the call, so its "unchanged" check failed).
	linked := filepath.Join(dir, "linked")
	if err := os.WriteFile(linked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(linked, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(linked, 0o644); err != nil {
		t.Fatal(err)
	}
	tightenPath(t, linked)
	if info, _ := os.Stat(linked); info.Mode().Perm() != 0o644 {
		t.Errorf("a file with two links changed to %o", info.Mode().Perm())
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	tightenPath(t, sub)
	if info, _ := os.Stat(sub); info.Mode().Perm() != 0o700 {
		t.Errorf("folder = %o", info.Mode().Perm())
	}
}

// tightenPath runs TightenReadable on an open handle of path, as every caller does.
func tightenPath(t *testing.T, path string) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := TightenReadable(file); err != nil {
		t.Fatal(err)
	}
}

// Rules count when the Dropbox root's rules file names the folder in an active line.
func TestDropboxRules(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Dropbox")
	folder := filepath.Join(root, "Backup", ".config", "coop")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	rules := filepath.Join(root, "rules.dropboxignore")
	if DropboxRules(folder) {
		t.Error("no rules file counted as rules")
	}
	for body, want := range map[string]bool{
		"# Dropbox template\n# /Backup/.config/coop/runfiles/\n": false,
		"/Backup/.config/coop/runfiles/\n":                       true,
		"!/Backup/.config/coop/coop.conf\n":                      true,
		"/Backup/.config/other/\n":                               false,
	} {
		if err := os.WriteFile(rules, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := DropboxRules(folder); got != want {
			t.Errorf("%q = %v, want %v", body, got, want)
		}
	}
	if DropboxRules(t.TempDir()) {
		t.Error("a folder outside Dropbox counted")
	}
}

// A rename lives in the folder, so WriteFileAtomic must sync that folder after it, and a failed sync
// must reach the caller: "saved" would otherwise be true only until a power loss.
func TestWriteFileAtomicSyncsTheFolderAfterTheRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "record")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	original := syncFolder
	t.Cleanup(func() { syncFolder = original })
	var synced []string
	fail := error(nil)
	syncFolder = func(dir string) error {
		data, _ := os.ReadFile(path)
		synced = append(synced, dir+" "+string(data))
		return errors.Join(original(dir), fail)
	}
	if err := WriteFileAtomic(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Dir(path) + " new"}; !slices.Equal(synced, want) {
		t.Errorf("synced = %q, want %q", synced, want)
	}
	synced = nil
	if err := WriteCacheFile(path, []byte("cached")); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != "cached" || len(synced) > 0 {
		t.Errorf("a cache file holds %q and synced %q, want its folder left alone", data, synced)
	}
	readOnly := path + "-read-only"
	if err := WriteCacheFileMode(readOnly, []byte("run"), 0o444); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(readOnly); err != nil || info.Mode().Perm() != 0o444 || len(synced) > 0 {
		t.Errorf("a cache file with a mode: %v, %v, synced %q", info, err, synced)
	}
	fail = syscall.EIO
	if err := WriteFileAtomicMode(path, []byte("newer"), 0o600); !errors.Is(err, syscall.EIO) {
		t.Errorf("err = %v, want the folder's sync failure", err)
	}
	// A filesystem that cannot sync a folder has still taken the write.
	for _, fail = range []error{syscall.ENOTTY, syscall.EINVAL, syscall.ENOTSUP, syscall.ENOSYS} {
		if err := WriteFileAtomic(path, []byte(fail.Error())); err != nil {
			t.Errorf("a folder sync that fails with %v: %v", fail, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != fail.Error() {
			t.Errorf("after %v the file holds %q, %v", fail, data, err)
		}
	}
	// So has a folder that another process moves before the sync.
	moved := filepath.Join(t.TempDir(), "stage")
	if err := os.Mkdir(moved, 0o700); err != nil {
		t.Fatal(err)
	}
	syncFolder = func(dir string) error { return errors.Join(os.Rename(dir, dir+"-done"), original(dir)) }
	if err := WriteFileAtomic(filepath.Join(moved, "record"), []byte("kept")); err != nil {
		t.Errorf("a folder moved before its sync: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(moved+"-done", "record")); err != nil || string(data) != "kept" {
		t.Errorf("the moved folder's file holds %q, %v", data, err)
	}
	// So has a folder that cannot be opened to sync.
	syncFolder = original
	writeOnly := filepath.Join(t.TempDir(), "write-only")
	if err := os.Mkdir(writeOnly, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(writeOnly, 0o700) }) // so TempDir can remove it
	if err := WriteFileAtomic(filepath.Join(writeOnly, "record"), nil); err != nil {
		t.Errorf("write-only folder: %v", err)
	}
}
