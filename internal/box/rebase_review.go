package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// The loop retains the whole transaction. Approval can only record a
// decision on this exact version. It never writes the individual files.
type rebaseReview struct {
	Settings               map[string][32]byte `json:",omitempty"`
	WorkerTask             string              `json:",omitempty"`
	ReviewDigest           string              `json:",omitempty"`
	Parent                 string
	Fork                   forkspace.Identity
	Before, After, Request string
	Git                    []string
}

func (r rebaseReview) digest(group HostFilesReview) string {
	keys := make([]string, len(group.Changes))
	for j, change := range group.Changes {
		keys[j] = change.approvalKey()
	}
	data, _ := json.Marshal([]any{"coop-rebase-v1", r, group.checkout, group.Changes, keys})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (r HostFilesReview) RebaseFork() string {
	if r.rebase == nil {
		return ""
	}
	return r.rebase.Fork.Name
}

// WorkerTask identifies the host assignment supplying this work.
func (r HostFilesReview) WorkerTask() string {
	if r.rebase != nil {
		return r.rebase.WorkerTask
	}
	return ""
}

// ForkReview reports whether this approval covers review commits.
func (r HostFilesReview) ForkReview() bool {
	return r.rebase != nil && r.rebase.ReviewDigest != "" && r.WorkerTask() == ""
}

type rebasePath struct {
	path, trigger, settings    string
	from, to, oldMode, newMode string
}

// ReviewForkUpdate binds approval to the worker or reviewer that supplied the commits.
func ReviewForkUpdate(ctx context.Context, parent string, id forkspace.Identity, before, after, request, digest, worker string) (HostFilesReview, error) {
	var empty HostFilesReview
	if err := forkspace.ValidateGenerationWorkspace(parent, id); err != nil {
		return empty, err
	}
	parent = hostFilesProject(parent)
	ws := forkspace.Workspace(parent, id.Name)
	return reviewGitUpdate(ctx, ws, parent, id, before, after, request, digest, worker, nil)
}

func reviewGitUpdate(ctx context.Context, ws, parent string, id forkspace.Identity, before, after, request, digest, worker string, local map[string]bool) (HostFilesReview, error) {
	var empty HostFilesReview
	inventory, err := inventoryCheckout(ws, nil)
	if err != nil {
		return empty, err
	}
	var skipped []string
	if local != nil {
		skipped, err = skippedFolders(ws, inventory.unreadable)
	} else if folders := slices.Sorted(maps.Keys(inventory.unreadable)); len(folders) != 0 {
		// The fork's box can close any folder it owns, and with it the settings
		// that name the programs this review has to show. Git's answer is no
		// help: the box can write the ignore rules too.
		err = fmt.Errorf("co:op cannot read the folder %q, so it cannot check which programs these commits change. Remove it or make it readable for your user, then try again: %w", filepath.Join(ws, folders[0]), os.ErrPermission)
	}
	if err != nil {
		return empty, err
	}
	t := &hostFileTree{root: ws, inventory: inventory, profile: ignoredProfile(ws), children: map[string]map[string]string{}}
	var inputs activationInputs
	named := readGitTargets(t)
	rules := activationRules(t, named, &inputs)
	if inputs.err != nil {
		return empty, inputs.err
	}
	settings := map[string][32]byte{}
	protected := map[string]bool{}
	for _, paths := range []map[string]uint32{rules.flags, rules.reserved} {
		for rel, flags := range paths {
			if flags&(fsfilter.ReadOnly|fsfilter.Frozen) != 0 {
				protected[hostsurface.Key(rel)] = true
			}
		}
	}
	for _, dir := range append(named.hooks, forkspace.HooksFolder(ws)) {
		if dir != "" {
			protected[hostsurface.Key(dir)] = true
		}
	}
	for _, target := range named.targets {
		protected[hostsurface.Key(target.Path)] = true
	}
	var delta []rebasePath
	review := false
	err = forkspace.VisitTreeDelta(ctx, ws, before, after, func(header, name string) error {
		fields := strings.Fields(header)
		if len(fields) != 5 || !filepath.IsLocal(name) || filepath.Clean(name) != name || !utf8.ValidString(name) || len(delta) >= 100000 {
			return errors.New("cannot check the complete rebase delta")
		}
		if slices.ContainsFunc(skipped, func(folder string) bool {
			return covers([]string{hostsurface.Key(folder)}, hostsurface.Key(name))
		}) {
			return fmt.Errorf("co:op cannot read the folder of %q", name)
		}
		p := rebasePath{path: name, oldMode: fields[0], newMode: fields[1], from: fields[2], to: fields[3]}
		for rel := hostsurface.Key(name); rel != "." && rel != "/"; rel = path.Dir(rel) {
			if protected[rel] {
				p.trigger = "Git or an agent can load this file on this computer."
			}
			for _, at := range inputs.using[rel] {
				p.trigger = hostsurface.HookTargetTrigger
				if _, seen := settings[at]; !seen {
					settings[at] = sha256.Sum256(inputs.files[at])
				}
			}
		}
		for suffix := name; suffix != ""; {
			if trigger, ok := hostsurface.HostFile(hostsurface.Key(suffix)); ok {
				p.trigger, p.settings = trigger, suffix
				break
			}
			_, suffix, _ = strings.Cut(suffix, "/")
		}
		if local[name] && p.trigger == "" {
			p.trigger = "Git or another tool can load this file on this computer."
		}
		if p.trigger != "" {
			review = true
		}
		delta = append(delta, p)
		return nil
	})
	if err != nil || !review {
		return empty, err
	}
	if len(delta) > maxHostFileCount {
		return empty, errors.New("too many changes to review the rebase as one update")
	}
	group := HostFilesReview{Repo: ws, rebase: &rebaseReview{Settings: settings, WorkerTask: worker, ReviewDigest: digest, Parent: parent, Fork: id, Before: before, After: after, Request: request}}
	for _, target := range append(rules.git, named.targets...) {
		group.rebase.Git = append(group.rebase.Git, target.Origin+"\x00"+target.Kind+"\x00"+target.Path)
	}
	slices.Sort(group.rebase.Git)
	root, err := safefile.OpenRoot(ws)
	if err != nil {
		return empty, err
	}
	defer root.Close()
	hidden := NewShadowDecider(ws)
	budget := 4 << 20
	// Read settings first. A program newly named by this version has to be
	// in the same review, even if Git lists the program before its settings.
	slices.SortStableFunc(delta, func(a, b rebasePath) int {
		if (a.trigger == "") == (b.trigger == "") {
			return 0
		}
		if a.trigger == "" {
			return 1
		}
		return -1
	})
	origin := fmt.Sprintf("Fork %s rebase %s to %s. On resume the whole update goes to that fork for review.", id.Name, before, after)
	if worker != "" {
		origin = fmt.Sprintf("%s to %s", before, after)
	} else if digest != "" {
		origin = fmt.Sprintf("Review commits for fork %s from %s to %s. On resume the fork applies the whole update and continues its review.", id.Name, before, after)
	}
	helpers := map[string]bool{}
	for _, p := range delta {
		change := HostFileChange{Box: id.Name, Path: p.path, Trigger: p.trigger,
			Origin: origin}
		if change.Trigger == "" && !helpers[hostsurface.Key(p.path)] {
			// Companion files can be huge, binary or links. Bind their precise
			// Git identities without interpreting or disclosing their contents.
			change.Trigger = fmt.Sprintf("Same Git update. Object %s (%s) to %s (%s).", p.from, p.oldMode, p.to, p.newMode)
			switch {
			case p.oldMode == "000000":
				change.Operation = "create"
			case p.newMode == "000000":
				change.Operation = "delete"
			case p.from == p.to:
				change.Operation = "mode"
			default:
				change.Operation = "modify"
			}
			group.Changes = append(group.Changes, change)
			continue
		}
		if change.Trigger == "" {
			change.Trigger = hostsurface.HookTargetTrigger
		}
		for rel := p.path; rel != "."; rel = path.Dir(rel) {
			if omit, err := hidden(rel); omit || err != nil {
				return empty, errors.New("a hidden startup file cannot be shown in a rebase review")
			}
		}
		old, err := rebaseBlob(ctx, ws, p.from, p.oldMode, &budget, p.path, local != nil)
		if err != nil {
			return empty, err
		}
		next, err := rebaseBlob(ctx, ws, p.to, p.newMode, &budget, p.path, local != nil)
		if err != nil {
			return empty, err
		}
		change.BaseSHA256, change.BaseMode = old.sha256, old.mode
		change.CandidateSHA256, change.Mode = next.sha256, next.mode
		switch {
		case !old.exists:
			change.Operation = "create"
		case !next.exists:
			change.Operation = "delete"
		case bytes.Equal(old.data, next.data):
			change.Operation = "mode"
		default:
			change.Operation = "modify"
		}
		if commands, ok := hostsurface.FileCommandsIn(hostsurface.Key(p.settings), next.data, strings.TrimSuffix(p.path, p.settings)); ok {
			change.readHelpers(root, commands, hostFilesManifest{})
			if !change.Applicable() {
				return empty, errors.New(change.Conflict)
			}
			for _, helper := range change.helpers {
				helpers[hostsurface.Key(helper.Name)] = true
				helpers[hostsurface.Key(helper.Resolved)] = true
				change.Names = append(change.Names, helper.Name)
			}
			change.Unread = commands.Notes(func(string) bool { return true })
		}
		change.Diff, change.Refused = hostFileDiff(old.data, next.data, &change)
		if change.Refused != "" {
			return empty, fmt.Errorf("cannot review rebase file %q: %s", p.path, change.Refused)
		}
		group.Changes = append(group.Changes, change)
	}
	group.checkout, err = group.checkoutBase()
	return group, err
}

type rebaseBlobBuffer struct {
	out    bytes.Buffer
	budget *int
}

func (b *rebaseBlobBuffer) Write(data []byte) (int, error) {
	if len(data) > *b.budget || b.out.Len()+len(data) > maxHostFileBytes {
		return 0, errors.New("rebase file exceeds the review limit")
	}
	*b.budget -= len(data)
	return b.out.Write(data)
}

func rebaseBlob(ctx context.Context, ws, object, mode string, budget *int, name string, checkout bool) (hostFileState, error) {
	var file hostFileState
	switch mode {
	case "000000":
		return file, nil
	case "100644":
		file.mode = 0644
	case "100755":
		file.mode = 0755
	default:
		return file, errors.New("a linked file or submodule cannot be shown as an ordinary file in startup approval")
	}
	data := &rebaseBlobBuffer{budget: budget}
	var err error
	if checkout {
		err = forkspace.ObserveCheckoutBlob(ctx, ws, object, name, data)
	} else {
		err = forkspace.ObserveBlob(ctx, ws, object, data)
	}
	if err != nil {
		return file, err
	}
	digest := sha256.Sum256(data.out.Bytes())
	file.exists, file.data, file.sha256 = true, data.out.Bytes(), hex.EncodeToString(digest[:])
	return file, nil
}

// Review only the immutable endpoints of a waiting installation. The fork
// controller owns the rest of the journal and revalidates it under its lock.
func waitingRebase(ctx context.Context, parent string, id forkspace.Identity) (HostFilesReview, string, error) {
	var empty HostFilesReview
	body, err := forkspace.ReadRecord(forkspace.RebaseInstallPath(parent, id), "rebase installation", 8<<20)
	if errors.Is(err, os.ErrNotExist) {
		return empty, "", nil
	}
	if err != nil {
		return empty, "", err
	}
	var record struct {
		Version                        int
		Phase, Head, Request, Approval string
		Fork                           forkspace.Identity
		Original                       struct{ Head string }
		Review                         struct{ Digest, Draft, Subject string }
	}
	if err = json.Unmarshal(body, &record); err != nil {
		return empty, "", err
	}
	if record.Phase != "waiting" {
		return empty, "", nil
	}
	if record.Version != 1 || record.Fork != id || record.Request == "" || len(record.Approval) != 64 {
		return empty, "", ErrHostFilesChanged
	}
	worker := ""
	if record.Review.Draft != "" {
		worker = record.Review.Subject
	}
	group, err := ReviewForkUpdate(ctx, parent, id, record.Original.Head, record.Head, record.Request, record.Review.Digest, worker)
	if err != nil {
		return empty, "", err
	}
	if !group.Pending() || group.Digest() != record.Approval {
		return empty, "", ErrHostFilesChanged
	}
	answer, err := forkspace.ReadRecord(filepath.Join(forkspace.StateDir(parent), rebaseAnswerName(record.Approval)), "rebase decision", 16)
	if errors.Is(err, os.ErrNotExist) {
		return group, "", nil
	}
	if err != nil {
		return empty, "", err
	}
	if string(answer) != "yes" && string(answer) != "no" {
		return empty, "", ErrHostFilesChanged
	}
	return group, string(answer), nil
}

// ForgetRebaseDecision drops a consumed answer under the fork state lock.
func ForgetRebaseDecision(parent, digest string) error {
	if decoded, err := hex.DecodeString(digest); err != nil || len(decoded) != sha256.Size {
		return ErrHostFilesChanged
	}
	root, err := forkspace.OpenStateRoot(parent, "", false)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = root.Remove(rebaseAnswerName(digest)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func rebaseAnswerName(digest string) string { return ".rebase-answer-" + digest }

func rebaseGroups(parent string) ([]HostFilesReview, error) {
	entries, err := os.ReadDir(forkspace.StateDir(parent))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var groups []HostFilesReview
	var problems error
	for _, entry := range entries {
		prefix, ok := strings.CutSuffix(entry.Name(), ".rebase-install.json")
		if !ok {
			continue
		}
		dot := strings.LastIndexByte(prefix, '.')
		if dot <= 0 {
			continue
		}
		id := forkspace.Identity{Name: prefix[:dot], Generation: forkspace.Generation(prefix[dot+1:])}
		if !forkspace.ValidExistingName(id.Name) || !forkspace.ValidGeneration(id.Generation) {
			continue
		}
		group, answer, err := waitingRebase(context.Background(), parent, id)
		if err != nil {
			problems = errors.Join(problems, err)
			continue
		}
		if answer == "" && group.Pending() {
			groups = append(groups, group)
		}
	}
	return groups, problems
}

// RebaseDecision returns a host answer only for the controller's exact
// pending installation. Missing and stale approval cannot authorize writes.
func RebaseDecision(ctx context.Context, parent string, id forkspace.Identity, digest string) (string, error) {
	group, answer, err := waitingRebase(ctx, parent, id)
	if err != nil || !group.Pending() || group.Digest() != digest {
		return "", errors.Join(ErrHostFilesChanged, err)
	}
	return answer, nil
}

func (r HostFilesReview) answerRebase(ctx context.Context, yes bool) (HostFilesResult, error) {
	var result HostFilesResult
	if r.LocalWorker() {
		return r.answerLocal(ctx, yes)
	}
	parent, id := r.rebase.Parent, r.rebase.Fork
	unlock, err := forkspace.LockStateContext(ctx, parent, id.Name)
	if err != nil {
		return result, err
	}
	defer unlock()
	digest := r.Digest()
	if answer, err := RebaseDecision(ctx, parent, id, digest); err != nil || answer != "" {
		return result, errors.Join(ErrHostFilesChanged, err)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	root, err := forkspace.OpenStateRoot(parent, "", false)
	if err != nil {
		return result, err
	}
	defer root.Close()
	file, name, err := forkspace.CreateTempIn(root, ".answer-")
	if err != nil {
		return result, err
	}
	defer root.Remove(name)
	answer := "no"
	if yes {
		answer = "yes"
	}
	_, err = file.WriteString(answer)
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		return result, err
	}
	return result, root.Rename(name, rebaseAnswerName(digest))
}

const maxSettingsScopes = 4096

var errSettingsBudget = errors.New("too many agent settings to verify this fork update")

// Reuse bytes for aliases, but count each interpretation against one
// publication budget. Bind approval to settings that name a changed
// helper, without coupling independent subprojects.
type activationInputs struct {
	files        map[string][]byte
	using        map[string][]string
	bytes, reads int
	err          error
}

func (a *activationInputs) read(root, at string) ([]byte, error) {
	if a == nil {
		return readSmallFile(root, at)
	}
	if a.err != nil {
		return nil, a.err
	}
	if a.files == nil {
		a.files = make(map[string][]byte)
		a.using = make(map[string][]string)
	}
	a.reads++
	if a.reads > maxSettingsScopes {
		a.err = errSettingsBudget
		return nil, a.err
	}
	data, ok := a.files[at]
	if !ok {
		var err error
		data, err = readSmallFile(root, at)
		if err != nil {
			return nil, err
		}
		a.files[at] = data
	}
	a.bytes += len(data)
	if a.bytes > 16<<20 {
		a.err = errSettingsBudget
		return nil, a.err
	}
	return data, nil
}

func (a *activationInputs) add(setting, rel string, target resolved) {
	bind := func(name string) {
		a.bytes += len(name) + len(setting)
		if a.bytes > 16<<20 {
			a.err = errSettingsBudget
			return
		}
		key := hostsurface.Key(name)
		a.using[key] = append(a.using[key], setting)
	}
	bind(rel)
	for _, link := range target.links {
		bind(link)
	}
	if target.ok {
		name := path.Join(append([]string{target.final}, target.missing...)...)
		if name != rel {
			bind(name)
		}
	}
}
