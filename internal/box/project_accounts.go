package box

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/preset"
)

// ProjectAccount is a project selection of a named account. A model change
// or a retry on the same account doesn't change which account a project can use.
type ProjectAccount struct {
	Source   string `json:"source"`
	Provider string `json:"provider"`
	Account  string `json:"account"`
}

// ProjectAccounts considers only explicit pins. An ordinary ladder still rotates
// under the host's account policy. A pin to the host default adds no new access.
func ProjectAccounts(cfg *config.Config, source string, targets []agents.Target) []ProjectAccount {
	var pins []ProjectAccount
	for _, target := range targets {
		for _, name := range target.Accounts {
			if name == "" || cfg != nil && name == cfg.DefaultProfileOf(target.Provider) {
				continue
			}
			pins = append(pins, ProjectAccount{source, target.Provider, name})
		}
	}
	return pins
}

// PresetAccounts excludes a global preset chosen by the person. A project loop
// naming that preset is checked separately as a selection by the loop stage.
func PresetAccounts(cfg *config.Config, repo string, p *preset.Preset) []ProjectAccount {
	if p == nil || p.Dir != filepath.Join(repo, preset.Dir, p.Name) {
		return nil
	}
	return SelectedPresetAccounts(cfg, "preset "+p.Name, p)
}

// SelectedPresetAccounts includes the server a helper uses even when the lead is unpinned.
func SelectedPresetAccounts(cfg *config.Config, source string, p *preset.Preset) []ProjectAccount {
	return append(ProjectAccounts(cfg, source, p.LeadTargets), ProjectAccounts(cfg, source, helperTargets(p))...)
}

func helperTargets(p *preset.Preset) []agents.Target {
	if server := p.HelperServer(); server != "" {
		return []agents.Target{{Provider: agents.ServerProvider, Accounts: []string{server}}}
	}
	return nil
}

// CheckHelperAccount checks the server separately. A missing helper must never be
// pruned as if it were an optional rung in the lead's fallback ladder.
func CheckHelperAccount(cfg *config.Config, repo, source string, p *preset.Preset) error {
	if targets := helperTargets(p); len(targets) != 0 {
		_, err := ApprovedProjectLadder(cfg, repo, source, targets)
		return err
	}
	return nil
}

type accountApproval struct {
	Home string           `json:"home"`
	Pins []ProjectAccount `json:"pins"`
}

// ProjectAccountReview binds permission to the checkout, account store and
// source that selected it. No credential or provider session data goes here.
type ProjectAccountReview struct {
	Pending        []ProjectAccount `json:"requests"`
	Scope          string           `json:"scope"`
	repo, file     string
	previous, next accountApproval
}

func accountApprovalFile(repo string) (string, error) {
	root, err := serviceStateRoot("project-accounts")
	if err != nil {
		return "", err
	}
	if err := networkstate.CheckPathExposure(root, []string{repo}); err != nil {
		return "", err
	}
	return filepath.Join(root, hiddenFilesName(repo)), nil
}

// ProjectAccountApprovalFile is watched by the desktop alongside the project configuration.
func ProjectAccountApprovalFile(repo string) string {
	file, _ := accountApprovalFile(canonicalWorkspace(repo))
	return file
}

func readAccountApproval(file string) (accountApproval, error) {
	var record accountApproval
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return record, nil
	}
	if err != nil {
		return record, err
	}
	defer f.Close()
	data, ok := readBounded(f, 1<<20)
	if !ok || json.Unmarshal(data, &record) != nil || record.Home == "" {
		return record, errors.New("cannot read the project's approved accounts")
	}
	return record, nil
}

func sortedPins(pins []ProjectAccount) []ProjectAccount {
	pins = slices.Clone(pins)
	slices.SortFunc(pins, func(a, b ProjectAccount) int {
		return cmp.Or(cmp.Compare(a.Source, b.Source), cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Account, b.Account))
	})
	return slices.Compact(pins)
}

func ReviewProjectAccounts(cfg *config.Config, repo string, pins []ProjectAccount) (ProjectAccountReview, error) {
	var r ProjectAccountReview
	if len(pins) == 0 {
		return r, nil
	}
	canonical, err := canonicalProjectDir(repo)
	if err != nil {
		return r, err
	}
	if cfg == nil || !filepath.IsAbs(cfg.ConfigDir) {
		return r, errors.New("project accounts need a host settings folder")
	}
	r.repo = canonical
	r.file, err = accountApprovalFile(canonical)
	if err != nil {
		return r, err
	}
	r.previous, err = readAccountApproval(r.file)
	if err != nil {
		return r, err
	}
	r.next = accountApproval{Home: canonicalWorkspace(cfg.NativeAuthorityConfig().ConfigDir), Pins: sortedPins(pins)}
	if _, err := encodeAccountApproval(r.next); err != nil {
		return r, err
	}
	body, err := json.Marshal([2]accountApproval{r.previous, r.next})
	if err != nil {
		return r, err
	}
	sum := sha256.Sum256(body)
	r.Scope = hex.EncodeToString(sum[:])
	approved := make(map[ProjectAccount]bool)
	if r.previous.Home == r.next.Home {
		for _, pin := range r.previous.Pins {
			approved[pin] = true
		}
	}
	for _, pin := range r.next.Pins {
		if !approved[pin] {
			r.Pending = append(r.Pending, pin)
		}
	}
	return r, nil
}

// MissingOn reports a named account this computer doesn't have. A shared
// preset may mention accounts only a teammate uses. Don't ask for those, or
// authorize a future login by quietly leaving the pin in a rotating ladder.
func (p ProjectAccount) MissingOn(cfg *config.Config) bool {
	_, err := os.Stat(filepath.Join(cfg.NativeAuthorityConfig().ConfigDir, p.Provider, "credentials", p.Account))
	return errors.Is(err, os.ErrNotExist)
}

type ProjectAccountRequired struct {
	Pin ProjectAccount
}

func (e *ProjectAccountRequired) Error() string {
	p := e.Pin
	return fmt.Sprintf("%s selects %s@%s. Run coop approve in this project to review the account", p.Source, p.Provider, p.Account)
}

// ApprovedProjectLadder returns the exact rungs a supervisor can expand. A
// missing named account must never turn into an unpinned rung (all accounts).
func ApprovedProjectLadder(cfg *config.Config, repo, source string, targets []agents.Target) ([]agents.Target, error) {
	r, err := ReviewProjectAccounts(cfg, repo, ProjectAccounts(cfg, source, targets))
	if err != nil || len(r.Pending) == 0 {
		return targets, err
	}
	missing := make(map[ProjectAccount]bool)
	for _, pin := range r.Pending {
		if !pin.MissingOn(cfg) {
			return nil, &ProjectAccountRequired{Pin: pin}
		}
		missing[pin] = true
	}
	var kept []agents.Target
	for _, target := range targets {
		if len(target.Accounts) > 0 {
			target.Accounts = slices.DeleteFunc(slices.Clone(target.Accounts), func(name string) bool {
				return missing[ProjectAccount{source, target.Provider, name}]
			})
			if len(target.Accounts) == 0 {
				continue
			}
		}
		kept = append(kept, target)
	}
	if len(kept) == 0 {
		first := r.Pending[0]
		target := first.Provider + "@" + first.Account
		return nil, &agents.SignInError{Need: agents.NotSignedIn, Target: target}
	}
	return kept, nil
}

// Approve writes exactly the reviewed set, so subsequent project changes
// cannot add account access to that answer.
func (r ProjectAccountReview) Approve(ctx context.Context) error {
	if len(r.Pending) == 0 {
		return nil
	}
	return withHiddenFilesLock(ctx, r.repo, func() error {
		current, err := readAccountApproval(r.file)
		if err != nil {
			return err
		}
		if current.Home != r.previous.Home || !slices.Equal(current.Pins, r.previous.Pins) {
			return errors.New("the approved accounts changed, run coop approve again")
		}
		return writeAccountApproval(r.file, r.next)
	})
}

func encodeAccountApproval(record accountApproval) ([]byte, error) {
	data, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	if len(data) >= 1<<20 {
		return nil, errors.New("the account approval record exceeds the 1 MiB limit")
	}
	return append(data, '\n'), nil
}

func writeAccountApproval(file string, record accountApproval) error {
	data, err := encodeAccountApproval(record)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	return config.WriteFileAtomicMode(file, data, 0600)
}

func snapshotProjectAccounts(parent, fork string) error {
	src, err := accountApprovalFile(parent)
	if err != nil {
		return err
	}
	record, err := readAccountApproval(src)
	if err != nil {
		return err
	}
	if len(record.Pins) == 0 {
		return retireProjectAccounts(fork)
	}
	dst, err := accountApprovalFile(fork)
	if err != nil {
		return err
	}
	return writeAccountApproval(dst, record)
}

func retireProjectAccounts(repo string) error {
	file, err := accountApprovalFile(repo)
	if err != nil {
		return err
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// TrialProjectAccounts gives a fresh evaluation workspace only the selections
// the host checked before staging the preset. The caller owns the workspace and
// retires its grants even if a failed trial keeps its files for inspection.
func TrialProjectAccounts(cfg *config.Config, workspace string, pins []ProjectAccount) (func() error, error) {
	repo, err := canonicalProjectDir(workspace)
	if err != nil {
		return nil, err
	}
	file, err := accountApprovalFile(repo)
	if err != nil {
		return nil, err
	}
	record := accountApproval{Home: canonicalWorkspace(cfg.NativeAuthorityConfig().ConfigDir), Pins: sortedPins(pins)}
	if err := writeAccountApproval(file, record); err != nil {
		return nil, err
	}
	return func() error { return retireProjectAccounts(repo) }, nil
}
