package cli

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/networkreport"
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

func (a *app) cmdDesktopLoadout(args []string) (int, error) {
	if len(args) != 0 {
		return 1, errors.New("__desktop-loadout takes no argument")
	}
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
	return 0, json.NewEncoder(os.Stdout).Encode(out)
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
