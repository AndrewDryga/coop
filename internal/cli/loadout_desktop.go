package cli

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/networkreport"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/sshagent"
)

// The desktop app's Loadout data: what agents used on this machine. It holds only what co:op
// counted or logged itself, never an estimate.

const (
	loadoutHours    = 7 * 24 // as far back as the usage records go
	loadoutRefusals = 20
)

type desktopLoadout struct {
	Version int                      `json:"version"`
	MCP     map[string]box.SecretUse `json:"mcp"` // requests, by box.MCPUsage's names
	SSH     []desktopSSHUse          `json:"ssh"`
	Refused []desktopSSHRefusal      `json:"ssh_refused"` // newest first
	// SSHUnread counts the runs whose SSH log could not be read, or did not keep every decision, so
	// the counts above can be short.
	SSHUnread int `json:"ssh_unread,omitempty"`
	// Servers is the person's shared MCP file, and ServersError why it could not be read.
	Servers       []desktopMCPServer      `json:"servers"`
	ServersDigest string                  `json:"servers_digest"`
	ServersError  string                  `json:"servers_error,omitempty"`
	Projects      []desktopLoadoutProject `json:"projects"`
	// Skills are the library's, then the ones each project keeps. SkillsError is why the library
	// could not be read.
	Skills       []desktopSkill `json:"skills"`
	SkillsDigest string         `json:"skills_digest"`
	SkillsError  string         `json:"skills_error,omitempty"`
}

type desktopMCPServer struct {
	Name     string   `json:"name"`
	URL      string   `json:"url,omitempty"`
	Program  string   `json:"program,omitempty"` // the command line, as the form edits it
	Token    string   `json:"token"`             // none, saved, missing, or own: only the file can change it
	Counted  bool     `json:"counted"`
	Testable bool     `json:"testable"`
	All      bool     `json:"all"`
	Projects []string `json:"projects"`
}

// desktopLoadoutProject is what one project's file asks for itself.
type desktopLoadoutProject struct {
	Folder  string              `json:"folder"`
	Name    string              `json:"name"` // as the counts and the shared servers name it
	Digest  string              `json:"digest"`
	SSH     []desktopSSHHost    `json:"ssh"`
	MCP     []desktopProjectMCP `json:"mcp"`
	MCPWait bool                `json:"mcp_waits,omitempty"` // its servers wait for coop approve
	// Hidden counts the tracked files that boxes do not see because of their names, and how many of
	// them a person showed. It is absent when the project has none or they could not be listed.
	Hidden *desktopHiddenFiles `json:"hidden_files,omitempty"`
	Error  string              `json:"error,omitempty"`
}

type desktopHiddenFiles struct {
	Shown int `json:"shown"`
	Total int `json:"total"`
}

// loadoutHiddenFiles counts a project's hidden tracked files. The page shows the list itself from
// coop approve --json, where a failure to list them is told.
func loadoutHiddenFiles(folder string) *desktopHiddenFiles {
	ctx, cancel := context.WithTimeout(context.Background(), loadoutHiddenWait)
	defer cancel()
	files, more, err := box.TrackedHiddenFiles(ctx, folder)
	if err != nil || len(files)+more == 0 {
		return nil
	}
	count := desktopHiddenFiles{Total: len(files) + more}
	for _, f := range files {
		if f.Approved {
			count.Shown++
		}
	}
	return &count
}

// loadoutHiddenWait bounds the count in one project: the page is read again every few seconds.
const loadoutHiddenWait = 5 * time.Second

type desktopSSHHost struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user,omitempty"`
	Key      string `json:"key,omitempty"`
	HostKey  string `json:"host_key,omitempty"`
	Approved bool   `json:"approved"`
	UseKey   string `json:"use_key,omitempty"`
}

type desktopProjectMCP struct {
	Name    string `json:"name"`
	Program string `json:"program"`
}

// desktopSSHUse is one server's sign-ins from one project's boxes in the last seven days.
type desktopSSHUse struct {
	Project string `json:"project"`
	Server  string `json:"server"` // host:port, "" for refusals that named none
	box.SecretUse
}

// desktopSSHRefusal is one kind of refused SSH request: what was asked, and why not.
type desktopSSHRefusal struct {
	Project string    `json:"project"`
	What    string    `json:"what"`
	Reason  string    `json:"reason"`
	Count   int       `json:"count"`
	Last    time.Time `json:"last"`
}

// cmdDesktopLoadout prints the page's data; args are the folders of the projects the app has open.
func (a *app) cmdDesktopLoadout(args []string) (int, error) {
	logs, unread, err := netSSHLogs()
	if err != nil {
		return 1, err
	}
	out := desktopLoadout{Version: 1, MCP: box.MCPUsage(), SSHUnread: unread}
	if out.MCP == nil {
		out.MCP = map[string]box.SecretUse{}
	}
	now := time.Now()
	out.SSH, out.Refused = sshLoadout(logs, now)
	for _, log := range logs {
		if sshLogShort(log, loadoutOldest(now)) {
			out.SSHUnread++
		}
	}
	out.Servers = []desktopMCPServer{}
	servers, digest, err := box.MCPServerInfos(a.cfg)
	if err != nil {
		out.ServersError = sentence(err.Error())
	}
	out.ServersDigest = digest
	for _, server := range servers {
		view := desktopMCPServer{Name: server.Name, URL: server.URL, Token: "none", Counted: server.Counted, All: server.All, Projects: server.Projects,
			Testable: server.Transport == "http" && !server.OwnAuth}
		if server.Command != "" {
			view.Program = joinWords(append([]string{server.Command}, server.Args...))
		}
		switch {
		case server.OwnAuth:
			view.Token = "own"
		case server.HasToken:
			view.Token = "saved"
		case server.TokenEnv != "":
			view.Token = "missing"
		}
		out.Servers = append(out.Servers, view)
	}
	shared, _ := box.PersonalMCPNames(a.cfg)
	out.Projects = []desktopLoadoutProject{}
	for _, folder := range args {
		out.Projects = append(out.Projects, a.loadoutProject(folder, shared))
	}
	if out.Skills, out.SkillsDigest, err = a.desktopSkills(out.Projects); err != nil {
		out.SkillsError = sentence(err.Error())
	}
	return 0, json.NewEncoder(os.Stdout).Encode(out)
}

func (a *app) loadoutProject(folder string, shared []string) desktopLoadoutProject {
	out := desktopLoadoutProject{Folder: folder, SSH: []desktopSSHHost{}, MCP: []desktopProjectMCP{}}
	fail := func(err error) desktopLoadoutProject {
		out.Error = sentence(err.Error())
		return out
	}
	var err error
	if out.Name, err = box.SecretProject(folder); err != nil {
		return fail(err)
	}
	out.Hidden = loadoutHiddenFiles(folder)
	settings, err := scaffold.ReadProjectSettings(folder)
	if err != nil {
		return fail(err)
	}
	out.Digest = settings.Digest
	hosts, err := box.ProjectSSHHosts(a.cfg, folder, settings.SSH)
	if err != nil {
		return fail(err)
	}
	for _, host := range hosts {
		out.SSH = append(out.SSH, desktopSSHHost{Host: host.Host, Port: host.Port, User: host.User, Key: host.Key, HostKey: host.HostKey,
			Approved: host.Approved, UseKey: host.UseKey})
	}
	p, err := project.Load(folder)
	if err != nil {
		return fail(err)
	}
	review, err := box.ReviewProjectMCP(folder, p, shared)
	if err != nil {
		return fail(err)
	}
	out.MCPWait = review.Pending()
	for _, name := range slices.Sorted(maps.Keys(review.Servers)) {
		if server := review.Servers[name]; !slices.Contains(review.Skipped, name) {
			out.MCP = append(out.MCP, desktopProjectMCP{Name: name, Program: joinWords(append([]string{server.Command}, server.Args...))})
		}
	}
	return out
}

func loadoutOldest(now time.Time) time.Time {
	return now.UTC().Truncate(time.Hour).Add(-(loadoutHours - 1) * time.Hour)
}

// sshLogShort says a run's log misses decisions, unless its last one is older than oldest. A full log
// counts as short at once: how many it dropped is written only when the run ends.
func sshLogShort(log sshagent.RunLogFile, oldest time.Time) bool {
	if log.Lost == 0 && log.Unreadable == 0 && len(log.Lines) < sshagent.MaxRunLogLines {
		return false
	}
	if len(log.Lines) == 0 {
		return true
	}
	last, err := time.Parse(time.RFC3339, log.Lines[len(log.Lines)-1].At)
	return err != nil || !last.Before(oldest)
}

// sshLoadout reads the last seven days of the runs' SSH logs: sign-ins and refusals per project,
// server and hour, and the refusals themselves, alike ones counted together.
func sshLoadout(logs []sshagent.RunLogFile, now time.Time) ([]desktopSSHUse, []desktopSSHRefusal) {
	oldest := loadoutOldest(now)
	uses, refusals := map[[2]string]*desktopSSHUse{}, map[[3]string]*desktopSSHRefusal{}
	hours := map[[2]string]map[time.Time]*box.SecretUseHour{}
	for _, log := range logs {
		for _, line := range log.Lines {
			at, err := time.Parse(time.RFC3339, line.At)
			if err != nil || at.Before(oldest) || line.Allowed && line.Kind != sshagent.KindSign {
				continue
			}
			server := ""
			if line.Host != "" {
				server = networkreport.HostPort(line.Host, strconv.Itoa(line.Port))
				if line.Port == 0 {
					server = line.Host
				}
			}
			key := [2]string{log.Project, server}
			use := uses[key]
			if use == nil {
				use = &desktopSSHUse{Project: log.Project, Server: server}
				uses[key], hours[key] = use, map[time.Time]*box.SecretUseHour{}
			}
			start := at.UTC().Truncate(time.Hour)
			hour := hours[key][start]
			if hour == nil {
				hour = &box.SecretUseHour{At: start}
				hours[key][start] = hour
			}
			if line.Allowed {
				use.Uses++
				hour.Uses++
				if at.After(use.LastUse) {
					use.LastUse = at
				}
				continue
			}
			use.Refused++
			hour.Refused++
			if at.After(use.LastRefused) {
				use.LastRefused = at
			}
			what, reason := netSSHLabel(line), netSSHSentence(line)
			same := [3]string{log.Project, what, reason}
			refusal := refusals[same]
			if refusal == nil {
				refusal = &desktopSSHRefusal{Project: log.Project, What: what, Reason: reason}
				refusals[same] = refusal
			}
			refusal.Count++
			if at.After(refusal.Last) {
				refusal.Last = at
			}
		}
	}
	signed := []desktopSSHUse{}
	for key, use := range uses {
		for _, hour := range hours[key] {
			use.Hours = append(use.Hours, *hour)
		}
		slices.SortFunc(use.Hours, func(x, y box.SecretUseHour) int { return x.At.Compare(y.At) })
		signed = append(signed, *use)
	}
	slices.SortFunc(signed, func(x, y desktopSSHUse) int {
		return strings.Compare(x.Project+"\x00"+x.Server, y.Project+"\x00"+y.Server)
	})
	refused := []desktopSSHRefusal{}
	for _, refusal := range refusals {
		refused = append(refused, *refusal)
	}
	slices.SortFunc(refused, func(x, y desktopSSHRefusal) int {
		if order := y.Last.Compare(x.Last); order != 0 {
			return order
		}
		return strings.Compare(x.Project+x.What+x.Reason, y.Project+y.What+y.Reason)
	})
	return signed, refused[:min(len(refused), loadoutRefusals)]
}
