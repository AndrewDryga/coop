package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
)

// coop net --json carries what coop net prints: the mode and what set it, the sentence, the approved
// rules, secret names and SSH hosts, and nothing pending when nothing is.
func TestNetAccessJSON(t *testing.T) {
	access := box.NetworkAccess{
		Mode: egress.Filtered, Source: box.AccessFromApproval,
		Approval: &networkstate.Approval{
			Envelope: []egress.Rule{{To: egress.Destination{Domain: "registry.terraform.io"}, Protocol: "tls", Ports: []int{443}}},
			SSH:      []networkstate.SSHGrant{{Host: "github.com", Port: 22, UseKey: "SHA256:key", HostKeys: []string{"a"}}},
		},
		// OLD_KEY is approved and no longer in the project file: a box does not get it.
		Secrets:         map[string][]string{"GH_TOKEN": {"GET https://api.github.com/**"}},
		ApprovedSecrets: map[string][]string{"GH_TOKEN": {"GET https://api.github.com/**"}, "OLD_KEY": {"GET https://old.example.com/**"}},
	}
	out := captureStdout(t, func() {
		if err := printNetAccessJSON("/repo", access, nil, nil); err != nil {
			t.Fatal(err)
		}
	})
	var got struct {
		Version int    `json:"version"`
		Mode    string `json:"mode"`
		Source  string `json:"source"`
		Summary string `json:"summary"`
		Rules   []struct {
			To struct {
				Domain string `json:"domain"`
			} `json:"to"`
			Ports []int `json:"ports"`
		} `json:"approved_rules"`
		Secrets []string `json:"approved_secrets"`
		SSH     []struct {
			Host string `json:"host"`
			Port int    `json:"port"`
		} `json:"approved_ssh"`
		Pending *struct{} `json:"pending"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	if got.Version != 1 || got.Mode != "filtered" || got.Source != "approval" || got.Summary != netModeExplanation(egress.Filtered, box.AccessFromApproval) {
		t.Errorf("header = %+v", got)
	}
	if len(got.Rules) != 1 || got.Rules[0].To.Domain != "registry.terraform.io" || got.Rules[0].Ports[0] != 443 ||
		len(got.Secrets) != 1 || got.Secrets[0] != "GH_TOKEN" || len(got.SSH) != 1 || got.SSH[0].Host != "github.com" || got.Pending != nil {
		t.Errorf("access = %+v", got)
	}
	if strings.Contains(out, "api.github.com") || strings.Contains(out, "SHA256:key") {
		t.Errorf("the JSON lists a secret's request lines or a key fingerprint:\n%s", out)
	}
}

// A request no approval covers is the JSON's pending block, with coop net's own headline and remedy.
func TestNetAccessJSONReportsAPendingRequest(t *testing.T) {
	a, _ := servicesProject(t, approveOtherRule, "")
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdNet([]string{"--json"}) })
	var got struct {
		Pending *struct {
			Headline string `json:"headline"`
			Remedy   string `json:"remedy"`
			Reason   string `json:"reason"`
			Refused  bool   `json:"refused"`
		} `json:"pending"`
	}
	if code != 0 || err != nil || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatalf("coop net --json = (%d, %v)\n%s", code, err, out)
	}
	if got.Pending == nil || got.Pending.Headline != netPendingHeadline || got.Pending.Remedy != netPendingReview || got.Pending.Reason == "" || got.Pending.Refused {
		t.Errorf("pending = %+v\n%s", got.Pending, out)
	}
}

// coop credentials --json lists each account's sign-in as a word, the command that fixes one that is
// not ok, and where its key comes from, and never a secret.
func TestCredentialsJSON(t *testing.T) {
	blocks := []accountBlock{{agent: "claude", rows: []accountRow{
		{profile: "work", isDefault: true},
		{profile: "old", signIn: agents.SignInAgain, remedy: "coop login claude@old"},
		{profile: "ci", env: true},
	}}, {agent: "codex", missingDefault: "personal"}}
	out := captureStdout(t, func() {
		if err := printCredentialsJSON(blocks); err != nil {
			t.Fatal(err)
		}
	})
	var got struct {
		Agents []struct {
			Agent    string `json:"agent"`
			Missing  string `json:"missing_default"`
			Accounts []struct {
				Account, SignIn, Login, Source string
				Default                        bool
			} `json:"accounts"`
		} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(out, `"sign_in"`, `"signin"`)), &got); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	if len(got.Agents) != 2 || got.Agents[1].Missing != "personal" || len(got.Agents[1].Accounts) != 0 {
		t.Fatalf("agents = %+v", got.Agents)
	}
	accounts := got.Agents[0].Accounts
	if len(accounts) != 3 || !accounts[0].Default || accounts[0].SignIn != "ok" || accounts[0].Source != "stored" ||
		accounts[1].SignIn != "sign_in_again" || accounts[1].Login != "coop login claude@old" || accounts[2].Source != "environment" {
		t.Errorf("accounts = %+v\n%s", accounts, out)
	}
	if !strings.Contains(out, `"accounts": []`) {
		t.Errorf("an agent with no accounts has no empty list:\n%s", out)
	}
}

// coop usage --json lists each account's limits with the used percentage and reset time as values.
func TestUsageJSON(t *testing.T) {
	used := 42.5
	rows := []usageCredential{{provider: "claude", account: "work"}}
	rows[0].quota.Plan = "Max"
	rows[0].quota.Buckets = append(rows[0].quota.Buckets, usageBucketForTest("5-hour", &used))
	rows[0].value.USD, rows[0].value.Available = 12.5, true
	out := captureStdout(t, func() {
		if err := printUsageJSON(rows, usageUnlisted{}); err != nil {
			t.Fatal(err)
		}
	})
	var got struct {
		Version  int `json:"version"`
		Accounts []struct {
			Agent, Account, Plan string
			Limits               []struct {
				Name        string   `json:"name"`
				UsedPercent *float64 `json:"used_percent"`
				ResetsAt    string   `json:"resets_at"`
			} `json:"limits"`
			Spend struct {
				USD       float64 `json:"usd"`
				Available bool    `json:"available"`
			} `json:"spend_30_days"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	if got.Version != 1 || len(got.Accounts) != 1 || got.Accounts[0].Plan != "Max" || len(got.Accounts[0].Limits) != 1 ||
		got.Accounts[0].Limits[0].UsedPercent == nil || *got.Accounts[0].Limits[0].UsedPercent != 42.5 ||
		!strings.HasSuffix(got.Accounts[0].Limits[0].ResetsAt, "Z") || got.Accounts[0].Spend.USD != 12.5 {
		t.Errorf("usage = %+v\n%s", got, out)
	}
}

// coop tasks add --json prints the new task's id, its task.md and its state on stdout.
func TestTasksAddJSON(t *testing.T) {
	repo := initRepo(t)
	a := &app{cfg: freshConfig(t)}
	a.cfg.RepoOverride = repo
	t.Chdir(repo)
	var code int
	var err error
	out := captureStdout(t, func() {
		captureStderr(t, func() {
			code, err = a.cmdTasks([]string{"add", "Fix login retries", "--json", "--context", "c", "--acceptance", "a", "--approach", "p", "--subtask", "s"})
		})
	})
	var got struct {
		Version int    `json:"version"`
		ID      string `json:"id"`
		Path    string `json:"path"`
		State   string `json:"state"`
	}
	if code != 0 || err != nil || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatalf("tasks add --json = (%d, %v)\n%s", code, err, out)
	}
	if got.Version != 1 || !strings.HasSuffix(got.ID, "-fix-login-retries") || got.State != "todo" || filepath.Base(got.Path) != "task.md" {
		t.Errorf("added = %+v", got)
	}
	if _, err := os.Stat(got.Path); err != nil {
		t.Errorf("task.md is not at the printed path: %v", err)
	}
}

func usageBucketForTest(name string, used *float64) agents.UsageBucket {
	return agents.UsageBucket{Name: name, Used: used, Reset: time.Date(2026, 12, 10, 18, 0, 0, 0, time.FixedZone("CST", -6*3600))}
}
