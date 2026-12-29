package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/shellword"
	"github.com/AndrewDryga/coop/internal/ui"
)

// approveReviewJSON is coop approve --json: the review a terminal would show, as values, and the
// digest that coop approve --digest <digest> --yes takes back.
type approveReviewJSON struct {
	Version int    `json:"version"`
	Project string `json:"project"`
	// Pending is false when nothing needs approval; the document then has no digest.
	Pending bool   `json:"pending"`
	Why     string `json:"why,omitempty"` // what a terminal prints under "Why approval is needed:"
	// Approved is the network approval a yes replaces, absent when there is none. Approve is the one
	// a yes saves, absent when only file access is pending.
	Approved *approveAccessJSON `json:"approved,omitempty"`
	Approve  *approveAccessJSON `json:"approve,omitempty"`
	// SecretScope explains the approved request syntax for display. Only
	// the underlying request lines belong to the approval and its digest.
	SecretScope []string `json:"secret_scope,omitempty"`
	// FileAccess is the paths a yes approves with mount protection (--case-exposure), as saved.
	// FileAccessDisplay is the same paths as the terminal prints them, hidden characters escaped.
	FileAccess        []string `json:"file_access,omitempty"`
	FileAccessDisplay []string `json:"file_access_display,omitempty"`
	// Uses and MCP are the project's uses: dependencies and mcp: servers a yes approves, each set only
	// when it differs from what was approved on this computer.
	Uses           []approveUseJSON          `json:"uses,omitempty"`
	MCP            *approveMCPJSON           `json:"mcp,omitempty"`
	PrivateFolders *folderReviewJSON         `json:"private_folders,omitempty"`
	Accounts       *box.ProjectAccountReview `json:"project_accounts,omitempty"`
	// UsesProblem is why the dependencies could not be read, hidden characters escaped: coop up
	// refuses until it is fixed. It is no approval, so a yes saves the rest and repeats it.
	UsesProblem string `json:"uses_problem,omitempty"`
	// SSHNotApproved is each box.ssh host a yes leaves out of the approval, and why.
	SSHNotApproved []approveSSHHostJSON `json:"ssh_not_approved,omitempty"`
	// SSHAfterYes is each box.ssh host with questions after the yes: its server's host keys, read only
	// then because the project file chose the server, and the offer of the one key the SSH agent holds
	// now. coop approve --digest <digest> --host-keys reads the keys. The digest covers these hosts.
	SSHAfterYes []approveSSHAfterYesJSON `json:"ssh_after_yes,omitempty"`
	// HostFiles is the changes boxes propose to files that run on this computer, such as Claude
	// Code's settings and hooks. It is a review of its own: no part of Pending, NeedsTerminal or
	// Digest, and answered by its own digest (host_files_approve.go).
	HostFiles *approveHostFilesJSON `json:"host_files,omitempty"`
	// MoreHostFiles are the other groups of files that wait, each with a digest and answer of its
	// own: HostFiles is only the first.
	MoreHostFiles []*approveHostFilesJSON `json:"more_host_files,omitempty"`
	// HiddenFiles is each tracked file that only a built-in secret name hides, and each approval of
	// one. Like HostFiles it is no part of Pending or Digest: a person decides file by file, with
	// coop approve --share-file or --unshare-file <path> --digest <digest> --yes, and --secret to share
	// a file marked so.
	HiddenFiles []approveHiddenFileJSON `json:"hidden_files,omitempty"`
	// MoreHiddenFiles is how many more such files there are past the list's bound.
	MoreHiddenFiles int `json:"more_hidden_files,omitempty"`
	// HiddenFilesError says why hidden_files could not be read.
	HiddenFilesError string `json:"hidden_files_error,omitempty"`
	// HiddenFilesErrorReason is "damaged_record" when coop approve --reset-hidden-files --yes answers
	// that error. Any other error has none.
	HiddenFilesErrorReason string `json:"hidden_files_error_reason,omitempty"`
	// NeedsTerminal says why only coop approve at a terminal can answer this review: a path JSON
	// cannot carry exactly. --yes refuses it.
	NeedsTerminal string `json:"needs_terminal,omitempty"`
	// ServicesNeedRules is set when no access review is pending but the project's services have no
	// network rules, which refuses every filtered launch.
	ServicesNeedRules string `json:"services_need_rules,omitempty"`
	// ServiceRules is the rules coop approve offers to add for those services, set with
	// ServicesNeedRules. When it adds any, they are this review: Pending is true, and a yes writes them
	// to project.yaml and approves them.
	ServiceRules *approveServiceRulesJSON `json:"service_rules,omitempty"`
	// ServicesMissingFiles is coop net's field of that name, set when nothing is pending.
	ServicesMissingFiles []netMissingServiceFileJSON `json:"services_missing_files,omitempty"`
	Digest               string                      `json:"digest,omitempty"`
}

type approveHiddenFileJSON struct {
	Path        string `json:"path"`
	PathDisplay string `json:"path_display"` // hidden characters escaped
	// Digest is the SHA-256 of the file as it is now, which an answer takes back. For a file that is
	// gone it is the approved one's.
	Digest string `json:"digest"`
	Size   int64  `json:"size,omitempty"`
	// Approved: boxes can read it as it is now. Changed: another version was approved, so it is hidden
	// again. Gone: an approval stands, and no file it could show is there.
	Approved bool `json:"approved,omitempty"`
	Changed  bool `json:"changed,omitempty"`
	Gone     bool `json:"gone,omitempty"`
	// PrivateKey is set when the content has a PEM private key in it.
	PrivateKey bool `json:"private_key,omitempty"`
	// Secret is set for a private key and for a name that is not only a certificate's, such as .env or
	// id_rsa. --yes shows such a file only beside --secret.
	Secret bool `json:"secret,omitempty"`
}

func hiddenFilesDocument(files []box.HiddenFile) []approveHiddenFileJSON {
	var rows []approveHiddenFileJSON
	for _, f := range files {
		rows = append(rows, approveHiddenFileJSON{Path: f.Path, PathDisplay: ui.SafeInline(f.Path), Digest: f.Digest, Size: f.Size,
			Approved: f.Approved, Changed: f.Changed, Gone: f.Gone, PrivateKey: f.PrivateKey, Secret: f.Secret})
	}
	return rows
}

// approveAccessJSON is a network approval as it is saved: the mode, the rules, the digest of each
// Compose service definition the rules pin, box.secrets' request lines and the box.ssh hosts with the
// client key and host keys they use.
type approveAccessJSON struct {
	Mode     egress.Mode             `json:"mode"`
	Rules    []egress.Rule           `json:"rules"`
	Services map[string]string       `json:"services,omitempty"`
	Secrets  map[string][]string     `json:"secrets,omitempty"`
	Optional []string                `json:"optional_secrets,omitempty"`
	SSH      []networkstate.SSHGrant `json:"ssh,omitempty"`
}

// approveServiceRulesJSON is coop approve's offer to add the rules a project's services lack.
type approveServiceRulesJSON struct {
	// Add is each service a yes writes a rule for, with the TCP ports its Compose definition states.
	Add []approveServiceRuleJSON `json:"add"`
	// Services is the digest of each Compose service definition the added rules pin, as the approval
	// saves it, so a definition that changes after the review changes the digest.
	Services map[string]string `json:"services,omitempty"`
	// Paste is each service a yes adds nothing for, because Coop cannot tell its port or pin its
	// definition, with the rule a person adds under box.egress_rules.
	Paste []approveServiceRuleJSON `json:"paste,omitempty"`
	// TurnOff says how to start the box without the project's services instead.
	TurnOff string `json:"turn_off"`
}

type approveServiceRuleJSON struct {
	Service string `json:"service"`
	Ports   []int  `json:"ports,omitempty"`
	Rule    string `json:"rule,omitempty"` // in Paste: the rule's text, with <port> for a port nobody stated
}

// approveUseJSON is one uses: dependency as coop approve shows it and a yes records it.
type approveUseJSON struct {
	Name string `json:"name"`
	Repo string `json:"repo"`
	// Location is the producer's checkout, or the remote dev server coop uses set named when Remote is
	// set. It is empty for an optional dependency that is not on this computer. LocationDisplay is the
	// same as a terminal prints it, hidden characters escaped.
	Location        string               `json:"location,omitempty"`
	LocationDisplay string               `json:"location_display,omitempty"`
	Remote          bool                 `json:"remote,omitempty"`
	Start           string               `json:"start"`
	InLoops         string               `json:"in_loops"`
	Ports           []approveUsePortJSON `json:"ports,omitempty"`
}

// approveUsePortJSON is a producer's port the box may reach, at its port on this computer.
type approveUsePortJSON struct {
	HostPort int `json:"host_port"`
	Port     int `json:"port"`
}

// approveMCPJSON is a project's mcp: servers as coop approve shows them.
type approveMCPJSON struct {
	Servers []approveMCPServerJSON `json:"servers"`
	// ReplacesAgentServers is set when the person has no shared MCP servers: these then replace the
	// servers in each agent's own config in this project's boxes.
	ReplacesAgentServers bool `json:"replaces_agent_servers,omitempty"`
}

type approveMCPServerJSON struct {
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	// CommandLine and EnvDisplay are the command and its variables as a terminal prints them: quoted
	// where a shell needs it, hidden characters escaped.
	CommandLine string   `json:"command_line"`
	EnvDisplay  []string `json:"env_display,omitempty"`
	// Skipped is set when one of the person's own servers has this name and runs instead: "shared"
	// for the shared MCP file, "agent" for an agent's own config.
	Skipped string `json:"skipped,omitempty"`
}

// approveSSHAfterYesJSON is a box.ssh host with questions after the yes: the request, the client key
// SSH to it uses, and what is asked.
type approveSSHAfterYesJSON struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	User    string `json:"user,omitempty"`
	Key     string `json:"key,omitempty"`      // box.ssh key: as written
	HostKey string `json:"host_key,omitempty"` // box.ssh host_key: only a server key with this fingerprint is offered
	// Changed is a host that is new or asks for something else than its approval.
	Changed bool `json:"changed,omitempty"`
	// UseKey is the fingerprint of the client key SSH to it uses, and UseKeyDisplay that key as a
	// terminal shows it. KeyNote says why the approval keeps a key the SSH agent no longer holds.
	UseKey        string `json:"use_key"`
	UseKeyDisplay string `json:"use_key_display"`
	KeyNote       string `json:"key_note,omitempty"`
	// ReadHostKeys is set when its server's host keys are read after the yes.
	ReadHostKeys bool `json:"read_host_keys,omitempty"`
	// AgentKey is the one key the SSH agent holds now, offered in place of UseKey, which it no longer
	// holds; --use-agent-key takes the offer.
	AgentKey        string `json:"agent_key,omitempty"`
	AgentKeyDisplay string `json:"agent_key_display,omitempty"`
}

type approveSSHHostJSON struct {
	Host   string `json:"host"`
	Port   int    `json:"port"`
	User   string `json:"user,omitempty"` // empty is any user
	Reason string `json:"reason"`
}

// approveDocumentVersion is the document's own version. 2 added the service rules offer and the uses:
// and mcp: reviews, which made pending true for a review with no approve and no file_access.
const approveDocumentVersion = 2

// approveDigestVersion names the digest's input. Change it whenever that input changes.
const approveDigestVersion = "coop-approve-review-v1"

// approveReviewDigest is the SHA-256 of approveDigestVersion and the JSON of everything a yes saves:
// the project, the network approval it replaces and the one it saves, the file access paths, the
// uses: and mcp: reviews, and the box.ssh hosts with questions after the yes. Both --json and --yes compute it here from the document's own values.
// encoding/json writes struct fields in order and map keys sorted, and every list is in the canonical
// order an approval stores it in, so one review always has one digest, and a review that saves
// anything else has another. The one exception, a value that is not valid UTF-8, sets NeedsTerminal,
// so --yes never answers it. The uses: and mcp: reviews, the service rules offer and the box.ssh
// questions are left out when there are none, so every other review keeps the digest it had before.
func approveReviewDigest(doc approveReviewJSON) string {
	type offer struct {
		Add      []approveServiceRuleJSON `json:"add"`
		Services map[string]string        `json:"services"`
	}
	var rules *offer
	if doc.ServiceRules != nil && len(doc.ServiceRules.Add) != 0 {
		rules = &offer{doc.ServiceRules.Add, doc.ServiceRules.Services}
	}
	data, err := json.Marshal(struct {
		Project        string                    `json:"project"`
		Approved       *approveAccessJSON        `json:"approved"`
		Approve        *approveAccessJSON        `json:"approve"`
		FileAccess     []string                  `json:"file_access,omitempty"`
		Uses           []approveUseJSON          `json:"uses,omitempty"`
		MCP            *approveMCPJSON           `json:"mcp,omitempty"`
		PrivateFolders *folderReviewJSON         `json:"private_folders,omitempty"`
		Accounts       *box.ProjectAccountReview `json:"project_accounts,omitempty"`
		ServiceRules   *offer                    `json:"service_rules,omitempty"`
		SSHAfterYes    []approveSSHAfterYesJSON  `json:"ssh_after_yes,omitempty"`
	}{doc.Project, doc.Approved, doc.Approve, doc.FileAccess, doc.Uses, doc.MCP, doc.PrivateFolders, doc.Accounts, rules, doc.SSHAfterYes})
	if err != nil {
		panic(err) // plain strings, maps and slices: encoding them cannot fail
	}
	sum := sha256.Sum256(append([]byte(approveDigestVersion+"\x00"), data...))
	return hex.EncodeToString(sum[:])
}

func validApproveDigest(digest string) bool {
	if len(digest) != sha256.Size*2 {
		return false
	}
	for _, c := range digest {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// approveReviewDocument is the review as values. review is either the read-only preview or a real
// review; both are read from the same inputs, so one request gives one document.
func approveReviewDocument(review *box.ProjectNetworkApproval, cases *box.CaseExposureReview, project approveProjectReviews) approveReviewJSON {
	doc := approveReviewJSON{Version: approveDocumentVersion, Project: review.Project()}
	if !review.Unchanged() && review.After() != nil {
		doc.Why = review.Pending().Sentence()
		doc.Approved, doc.Approve = approveAccess(review.Before()), approveAccess(review.After())
		doc.SecretScope = secretScopeNotes(review.After(), doc.Approve.Mode)
		for _, entry := range review.SSHPlan().Entries {
			switch {
			case entry.KeyProblem != "":
				doc.SSHNotApproved = append(doc.SSHNotApproved, approveSSHHostJSON{Host: entry.Request.Host,
					Port: entry.Request.Port, User: entry.Request.User, Reason: entry.KeyProblem})
			case entry.NeedsHostKeys() || entry.Repick != nil:
				doc.SSHAfterYes = append(doc.SSHAfterYes, approveSSHAfterYes(entry))
			}
		}
	}
	if cases != nil && len(cases.Pending) != 0 {
		doc.FileAccess = slices.Clone(cases.Paths)
		for _, path := range cases.Paths {
			doc.FileAccessDisplay = append(doc.FileAccessDisplay, ui.SafeInline(path))
		}
	}
	doc.Uses, doc.MCP = project.document()
	doc.PrivateFolders = folderReviewDocument(project.folders)
	doc.Accounts = project.accounts
	if project.usesErr != nil {
		doc.UsesProblem = ui.SafeInline(project.usesErr.Error())
	}
	doc.Pending = doc.Approve != nil || len(doc.FileAccess) != 0 || doc.Uses != nil || doc.MCP != nil || doc.PrivateFolders != nil || doc.Accounts != nil
	if doc.Pending {
		sealApproveReview(&doc)
	}
	return doc
}

func approveSSHAfterYes(entry box.SSHPlanEntry) approveSSHAfterYesJSON {
	host := approveSSHAfterYesJSON{Host: entry.Request.Host, Port: entry.Request.Port, User: entry.Request.User,
		Key: entry.Request.Key, HostKey: entry.Request.HostKey, Changed: entry.Changed, UseKey: entry.Key.Fingerprint,
		UseKeyDisplay: sshKeyText(entry.Key, entry.Held), KeyNote: entry.KeyNote, ReadHostKeys: entry.NeedsHostKeys()}
	if entry.Repick != nil {
		host.AgentKey, host.AgentKeyDisplay = entry.Repick.Fingerprint, sshKeyText(*entry.Repick, true)
	}
	return host
}

// sealApproveReview finishes a pending review: why only a terminal can answer it, if anything, and its
// digest. JSON writes each invalid UTF-8 byte as U+FFFD, so two such values would share a digest while
// a yes saves the raw bytes.
func sealApproveReview(doc *approveReviewJSON) {
	values := append([]string{doc.Project}, doc.FileAccess...)
	for _, use := range doc.Uses {
		values = append(values, use.Location)
	}
	if doc.MCP != nil {
		for _, server := range doc.MCP.Servers {
			values = append(append(values, server.Command), server.Args...)
			values = slices.AppendSeq(values, maps.Values(server.Env))
		}
	}
	doc.NeedsTerminal = notUTF8(values)
	doc.Digest = approveReviewDigest(*doc)
}

// approveProjectReviews is coop approve's review of a project's uses: dependencies and mcp: servers:
// each is nil when nothing in it waits for approval.
type approveProjectReviews struct {
	serve project.Serve
	// The desktop can offer a start even when resolution still needs a checkout.
	autoServices        bool
	autoServiceProjects []string
	uses                *box.UsesReview
	// usesErr is why the dependencies did not resolve. As at a terminal, it holds no other review up.
	usesErr        error
	accounts       *box.ProjectAccountReview
	folders        *box.PrivateFolderReview
	hidden         []box.HiddenFile // approved files that changed
	mcp            *box.ProjectMCPReview
	shared, native []string // the names of the person's own MCP servers
}

// reviewProjectDependencies reads them. A project.yaml that does not load has none: the network
// review reports it.
func (a *app) reviewProjectDependencies(ctx context.Context, repo string) (approveProjectReviews, error) {
	var reviews approveProjectReviews
	p, err := project.Load(repo)
	if err != nil {
		return reviews, nil
	}
	reviews.accounts, err = reviewAccountRequests(a.cfg, repo)
	if err != nil {
		return reviews, err
	}
	folders, err := box.ReviewPrivateFolders(repo, p.Box.Private)
	if err != nil {
		return reviews, err
	}
	if len(folders.Shared) > 0 {
		reviews.folders = &folders
	}
	reviews.hidden = box.ChangedTrackedFiles(repo)
	reviews.serve = p.Serve
	if len(p.Uses) != 0 {
		uses, err := box.ReviewUses(ctx, repo, p)
		if err != nil {
			reviews.usesErr = err
			// Keep the recovery instructions reachable for a missing checkout.
			for _, use := range p.Uses {
				if use.Start == project.StartAuto {
					reviews.autoServices = true
					break
				}
			}
		} else {
			for _, use := range uses.Uses {
				if use.Start == project.StartAuto && use.Path != "" && use.URL == "" && len(use.ReadyPorts()) > 0 {
					reviews.autoServices = true
					if !slices.Contains(reviews.autoServiceProjects, use.Path) {
						reviews.autoServiceProjects = append(reviews.autoServiceProjects, use.Path)
					}
				}
			}
			if uses.Pending() {
				reviews.uses = &uses
			}
		}
	}
	if len(p.MCP) != 0 {
		reviews.shared, reviews.native = box.ReviewMCPNames(a.cfg, repo)
		servers, err := box.ReviewProjectMCP(repo, p, reviews.shared)
		if err != nil {
			return reviews, err
		}
		if servers.Pending() {
			reviews.mcp = &servers
		}
	}
	return reviews, nil
}

// pending names the reviews that wait, as coop status --json's unapproved does.
func (r approveProjectReviews) pending() []string {
	var names []string
	if r.uses != nil {
		names = append(names, "uses")
	}
	if r.mcp != nil {
		names = append(names, "mcp")
	}
	if r.folders != nil {
		names = append(names, "private_folders")
	}
	if r.accounts != nil {
		names = append(names, "project_accounts")
	}
	if len(r.hidden) != 0 {
		names = append(names, "hidden_files")
	}
	return names
}

// document is the reviews as coop approve --json shows them, with what writeUsesReview and
// writeProjectMCPReview print at a terminal.
func (r approveProjectReviews) document() ([]approveUseJSON, *approveMCPJSON) {
	var uses []approveUseJSON
	if r.uses != nil {
		for _, use := range r.uses.Uses {
			location := use.Location()
			entry := approveUseJSON{Name: use.Name, Repo: use.Repo, Location: location, LocationDisplay: ui.SafeInline(location),
				Remote: use.URL != "", Start: use.Start, InLoops: use.InLoops}
			for _, port := range use.Ports {
				entry.Ports = append(entry.Ports, approveUsePortJSON{HostPort: port.HostPort, Port: port.Port})
			}
			uses = append(uses, entry)
		}
	}
	if r.mcp == nil {
		return uses, nil
	}
	servers := &approveMCPJSON{Servers: []approveMCPServerJSON{}, ReplacesAgentServers: len(r.shared) == 0}
	agentSkips := box.ClashingMCPNames(r.mcp.Servers, r.native)
	for _, name := range slices.Sorted(maps.Keys(r.mcp.Servers)) {
		server := r.mcp.Servers[name]
		entry := approveMCPServerJSON{Name: name, Command: server.Command, Args: server.Args, Env: server.Env,
			CommandLine: ui.SafeInline(shellword.Join(append([]string{server.Command}, server.Args...)))}
		for _, variable := range slices.Sorted(maps.Keys(server.Env)) {
			entry.EnvDisplay = append(entry.EnvDisplay, variable+"="+ui.SafeInline(server.Env[variable]))
		}
		switch {
		case slices.Contains(r.mcp.Skipped, name):
			entry.Skipped = "shared"
		case slices.Contains(agentSkips, name):
			entry.Skipped = "agent"
		}
		servers.Servers = append(servers.Servers, entry)
	}
	return uses, servers
}

// approve saves the reviews a yes answered, in a terminal's order, with a terminal's line for each.
func (r approveProjectReviews) approve(ctx context.Context) error {
	if r.uses != nil {
		if err := r.uses.Approve(); err != nil {
			return err
		}
		ui.OK("%s", usesApproveApproved)
	}
	if r.mcp != nil {
		if err := r.mcp.Approve(); err != nil {
			return err
		}
		ui.OK("%s", mcpApproveApproved)
	}
	if r.folders != nil {
		if err := r.folders.Approve(ctx); err != nil {
			return err
		}
		ui.OK("%s", shareFoldersApproved)
	}
	if r.accounts != nil {
		if err := r.accounts.Approve(ctx); err != nil {
			return err
		}
		ui.OK("%s", useAccountsApproved)
	}
	return nil
}

// notUTF8 names the paths that are not valid UTF-8, quoted with their bytes written as codes.
func notUTF8(paths []string) string {
	var bad []string
	for _, path := range paths {
		if !utf8.ValidString(path) {
			bad = append(bad, strconv.Quote(path))
		}
	}
	switch len(bad) {
	case 0:
		return ""
	case 1:
		return "The path " + bad[0] + " is not valid UTF-8, so JSON cannot carry it exactly."
	}
	return "The paths " + joinAnd(bad) + " are not valid UTF-8, so JSON cannot carry them exactly."
}

func approveAccess(approval *networkstate.Approval) *approveAccessJSON {
	if approval == nil {
		return nil
	}
	rules := approval.Envelope
	if rules == nil {
		rules = []egress.Rule{}
	}
	return &approveAccessJSON{Mode: approval.Posture, Rules: rules, Services: approval.Services,
		Secrets: approval.Secrets, Optional: approval.OptionalSecrets, SSH: approval.SSH}
}

// approvePreview is the review coop approve would show now, read without creating, locking or
// writing anything. With no access review pending, it is the service rules offer, as at a terminal,
// and the refusal that offer comes from is returned with it.
func (a *app) approvePreview(ctx context.Context, repo string, caseExposure bool) (approveReviewJSON, *box.ServicesNeedRules, error) {
	review, err := box.PreviewProjectNetwork(a.cfg, repo)
	if err != nil {
		return approveReviewJSON{}, nil, err
	}
	var cases *box.CaseExposureReview
	if caseExposure {
		paths, pending, err := box.CaseExposures(a.cfg, repo)
		if err != nil {
			return approveReviewJSON{}, nil, err
		}
		cases = &box.CaseExposureReview{Paths: paths, Pending: pending}
	}
	dependencies, err := a.reviewProjectDependencies(ctx, repo)
	if err != nil {
		return approveReviewJSON{}, nil, err
	}
	doc := approveReviewDocument(review, cases, dependencies)
	if doc.Pending {
		return doc, nil, nil
	}
	services, err := box.ProjectServicesRefusal(ctx, a.cfg, repo)
	if err != nil || services == nil {
		return doc, nil, err
	}
	// A yes adds the rules to the approval saved now, so the digest covers that approval too.
	access, err := box.ProjectNetworkAccess(ctx, a.cfg, repo)
	if err != nil {
		return doc, nil, err
	}
	offerServiceRulesDocument(&doc, services, access.Approval)
	return doc, services, nil
}

// offerServiceRulesDocument puts the service rules coop approve offers into doc, with the approval
// a yes adds them to. An offer that adds a rule is the review, with its digest; one that adds none only
// says what a person can do by hand.
func offerServiceRulesDocument(doc *approveReviewJSON, services *box.ServicesNeedRules, approved *networkstate.Approval) {
	doc.ServicesNeedRules = services.Headline()
	offer := services.Offer()
	rules := &approveServiceRulesJSON{Add: []approveServiceRuleJSON{}, TurnOff: services.TurnOff}
	doc.ServiceRules = rules
	for _, draft := range offer {
		rules.Add = append(rules.Add, approveServiceRuleJSON{Service: draft.Name, Ports: draft.Ports})
	}
	for _, draft := range services.Services {
		if !slices.ContainsFunc(offer, func(o box.ServiceDraft) bool { return o.Name == draft.Name }) {
			rules.Paste = append(rules.Paste, approveServiceRuleJSON{Service: draft.Name, Ports: draft.Ports, Rule: draft.RuleText()})
		}
	}
	if len(rules.Add) != 0 {
		rules.Services = services.OfferedDefinitions()
		doc.Approved = approveAccess(approved)
		doc.Pending = true
		sealApproveReview(doc)
	}
}

// approveJSON is coop approve --json. It saves nothing and asks nothing, so it needs no terminal.
func (a *app) approveJSON(repo string, caseExposure bool) (int, error) {
	doc, _, err := a.approvePreview(context.Background(), repo, caseExposure)
	if err != nil {
		return 1, err
	}
	if doc.Approve == nil && len(doc.FileAccess) == 0 {
		if access, err := box.ProjectNetworkAccess(context.Background(), a.cfg, repo); err == nil {
			doc.ServicesMissingFiles = netMissingServiceFiles(box.ServiceFilesMissingUnder(a.cfg, repo, access))
		}
	}
	groups, err := box.ReviewApprovalGroups(a.cfg, repo)
	if err != nil {
		return 1, err
	}
	for i, group := range groups {
		if i == 0 {
			doc.HostFiles = hostFilesDocument(group)
		} else {
			doc.MoreHostFiles = append(doc.MoreHostFiles, hostFilesDocument(group))
		}
	}
	if files, more, err := box.TrackedHiddenFiles(context.Background(), repo); err != nil {
		doc.HiddenFilesError = ui.SafeInline(err.Error())
		if errors.Is(err, box.ErrTrackedSharesDamaged) {
			doc.HiddenFilesErrorReason = "damaged_record"
		}
	} else {
		doc.HiddenFiles, doc.MoreHiddenFiles = hiddenFilesDocument(files), more
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return 1, err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return 0, err
}

// afterApprovePreview is a test-only point between the read-only check of --yes and its real review.
// Production leaves it nil.
var afterApprovePreview func()

// approveWithDigest is coop approve --digest <digest> --yes: it saves the pending review only when its
// digest is still the one given, and nothing else. The read-only check comes first, so a changed review
// creates nothing; the real review is then checked again, since it reads the project a second time,
// and the store's own digest fences its commit.
func (a *app) approveWithDigest(ctx context.Context, repo string, caseExposure bool, digest string, flags approveSSHFlags, shareFolders, useAccounts bool) (int, error) {
	shown, services, err := a.approvePreview(ctx, repo, caseExposure)
	if err != nil {
		return 1, err
	}
	if err := approveAnswerable(shown, digest, caseExposure); err != nil {
		return 1, err
	}
	// A client that predates this section must never approve access it did not display.
	if shown.PrivateFolders != nil && !shareFolders {
		return 1, errors.New("review the private folders first, then include --share-folders with --yes")
	}
	if shown.Accounts != nil && !useAccounts {
		return 1, errors.New("review the project accounts first, then include --use-accounts with --yes")
	}
	answers, err := approveSSHAnswers(shown, flags, digest, caseExposure)
	if err != nil {
		return 1, err
	}
	// The digest names the review the person said yes to, so only now are its servers contacted.
	var hosts []sshHostKeys
	if flags.hostKeysDigest != "" {
		if hosts, err = approveReadHostKeysAgain(ctx, shown, flags, digest, caseExposure); err != nil {
			return 1, err
		}
	}
	if afterApprovePreview != nil {
		afterApprovePreview()
	}
	if services != nil {
		// The digest named this offer, and addServiceRules saves only what the offer showed.
		return a.addServiceRules(ctx, repo, services)
	}
	review, err := box.ReviewProjectNetworkContext(ctx, a.cfg, repo)
	if err != nil {
		return 1, err
	}
	var cases *box.CaseExposureReview
	if caseExposure {
		if cases, err = box.ReviewCaseExposure(ctx, a.cfg, repo); err != nil {
			return 1, errors.Join(err, review.Close())
		}
	}
	dependencies, err := a.reviewProjectDependencies(ctx, repo)
	if err != nil {
		return 1, errors.Join(err, review.Close())
	}
	doc := approveReviewDocument(review, cases, dependencies)
	if err := approveAnswerable(doc, digest, caseExposure); err != nil {
		// A first review's marker goes, as after a no: nothing was approved.
		return 1, errors.Join(err, review.Discard(context.WithoutCancel(ctx)), review.Close())
	}
	if err := ctx.Err(); err != nil {
		return 1, errors.Join(err, review.Close())
	}
	// The network approval goes first: the store's digest fences it, so a request that moved since
	// the check saves nothing at all.
	code := 0
	if doc.Approve != nil || len(doc.FileAccess) != 0 {
		done := netApproveApproved
		if doc.Approve == nil {
			done = netCaseExposureApproved
		}
		// The answers settle the hosts the digest covers, with the keys read under the second digest; a
		// host left unsettled stays out of the approval, as at a terminal.
		ssh := projectSSHApproval(review, nil)
		var err error
		if doc.Approve != nil { // as at a terminal, box.ssh is settled only with a network approval
			err = ssh.apply(hosts, answers)
		}
		if err != nil {
			err = fmt.Errorf("nothing was approved: %w", errors.Join(err, review.Discard(context.WithoutCancel(ctx))))
		} else {
			err = commitProjectApproval(ctx, review, cases)
		}
		if code, err = reportApproval(errors.Join(err, review.Close()), done, approvedExcept(ssh.unsettled)); err != nil {
			return code, err
		}
	} else if err := review.Close(); err != nil {
		return 1, err
	}
	// Each records the review it read, which the digest just named, so an edit since is asked again.
	if err := dependencies.approve(ctx); err != nil {
		return 1, err
	}
	// A terminal reports a dependency that does not resolve after its questions too.
	if dependencies.usesErr != nil {
		ui.Warn("%s", ui.SafeInline(dependencies.usesErr.Error()))
	}
	services, err = box.ProjectServicesRefusal(ctx, a.cfg, repo)
	if err != nil || services == nil {
		return code, err
	}
	// The offer to add them is the next review, as a terminal asks it next.
	ui.Note("")
	ui.Warning(services.Headline(), "", services.TerminalRemedy())
	return code, nil
}

// approveAnswerable refuses a --yes the review in doc cannot take: nothing pending, a digest that is
// not this review's, or a path JSON cannot carry.
func approveAnswerable(doc approveReviewJSON, digest string, caseExposure bool) error {
	command := approveCommand(caseExposure)
	switch {
	case !doc.Pending:
		return ui.CommandFailed("Nothing is pending for this project, so nothing was approved", "",
			[2]string{"See the review:", command + " --json"})
	case doc.Digest != digest:
		return ui.CommandFailed("The pending review has another digest, so nothing was approved", "",
			[2]string{"See the review:", command + " --json"})
	case doc.NeedsTerminal != "":
		return ui.CommandFailed("This review needs a terminal, so nothing was approved", doc.NeedsTerminal,
			[2]string{"Approve it:", command})
	}
	return nil
}
