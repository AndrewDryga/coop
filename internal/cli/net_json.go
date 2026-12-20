package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
)

// netAccessJSON is coop net --json: what a new run in this project may reach, and whether one can
// start, as values.
type netAccessJSON struct {
	Version int    `json:"version"`
	Project string `json:"project"`
	// Mode is filtered, open or none (offline). Source is what set it: approval, host (COOP_EGRESS),
	// project (project.yaml) or default.
	Mode    egress.Mode `json:"mode"`
	Source  string      `json:"source"`
	Summary string      `json:"summary"` // the sentence coop net prints
	// Widening is the warning a launch prints when COOP_EGRESS allows more than the project asks.
	Widening string               `json:"widening,omitempty"`
	Rules    []egress.Rule        `json:"approved_rules"`
	Secrets  []string             `json:"approved_secrets,omitempty"` // names; their request lines stay in coop net
	SSH      []netApprovedSSHJSON `json:"approved_ssh,omitempty"`
	Pending  *netPendingJSON      `json:"pending,omitempty"`
	// ServicesNeedRules is set when the project's services need network rules nobody asked for yet,
	// which refuses every launch.
	ServicesNeedRules string `json:"services_need_rules,omitempty"`
	// ServicesMissingFiles are the files the approved services need and the host does not have. A
	// filtered start is refused until each exists; only the host can create them.
	ServicesMissingFiles []netMissingServiceFileJSON `json:"services_missing_files,omitempty"`
}

type netApprovedSSHJSON struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	User string `json:"user,omitempty"` // empty is any user
}

// netPendingJSON is a request no approval covers. New runs refuse until coop approve settles it,
// unless RunsOnApproval is set.
type netPendingJSON struct {
	Headline string `json:"headline"`
	Reason   string `json:"reason"`
	Remedy   string `json:"remedy"`
	// RunsOnApproval is set when the request only adds to what was approved: new runs start with
	// the approved access while the request waits.
	RunsOnApproval bool `json:"runs_on_approval"`
	// Refused is set when coop approve refuses the request itself, so project.yaml must change first.
	Refused       bool          `json:"refused"`
	RequestedMode egress.Mode   `json:"requested_mode,omitempty"`
	Add           []egress.Rule `json:"add,omitempty"`
	Remove        []egress.Rule `json:"remove,omitempty"`
}

func netSourceWord(source string) string {
	switch source {
	case box.AccessFromApproval:
		return "approval"
	case box.AccessFromHost:
		return "host"
	case box.AccessFromProject:
		return "project"
	}
	return "default"
}

// netMissingServiceFileJSON is one file a service needs, by its path in the repository.
type netMissingServiceFileJSON struct {
	Service string `json:"service"`
	Path    string `json:"path"`
}

func netMissingServiceFiles(missing []box.MissingServiceFile) []netMissingServiceFileJSON {
	var files []netMissingServiceFileJSON
	for _, file := range missing {
		files = append(files, netMissingServiceFileJSON{Service: file.Service, Path: file.Path})
	}
	return files
}

func printNetAccessJSON(repo string, access box.NetworkAccess, services *box.ServicesNeedRules, missing []box.MissingServiceFile) error {
	body, err := json.MarshalIndent(netAccessDocument(repo, access, services, missing), "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return err
}

func netAccessDocument(repo string, access box.NetworkAccess, services *box.ServicesNeedRules, missing []box.MissingServiceFile) netAccessJSON {
	doc := netAccessJSON{
		Version: 1, Project: repo, Mode: access.Mode, Source: netSourceWord(access.Source),
		Summary: netModeExplanation(access.Mode, access.Source), Widening: access.Widening, Rules: []egress.Rule{},
	}
	if access.Approval != nil {
		if access.Mode == egress.Filtered && access.Approval.Envelope != nil {
			doc.Rules = access.Approval.Envelope
		}
		for _, grant := range access.Approval.SSH {
			doc.SSH = append(doc.SSH, netApprovedSSHJSON{Host: grant.Host, Port: grant.Port, User: grant.User})
		}
	}
	doc.Secrets = slices.Sorted(maps.Keys(access.ApprovedSecrets))
	if access.Pending != nil {
		headline, remedy := netPendingWords(access)
		doc.Pending = &netPendingJSON{
			Headline: headline, Reason: access.Pending.Sentence(), Remedy: remedy, Refused: access.Refused != nil,
			RunsOnApproval: access.Pending.Additive,
			RequestedMode:  access.RequestedMode, Add: access.Add, Remove: access.Remove,
		}
	}
	if services != nil {
		doc.ServicesNeedRules = services.Headline()
	}
	doc.ServicesMissingFiles = netMissingServiceFiles(missing)
	return doc
}
