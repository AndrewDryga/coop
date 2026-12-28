package box

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
)

// A secret review is what a person is shown before they save a value for a project: what the
// project's box.secrets asks for, what is saved on this machine and for which hosts, and what is
// approved. It holds no value and no decoy. Its digest ties a save to exactly this picture.

// SecretReviewVersion versions the review document.
const SecretReviewVersion = 1

// SecretReviewEntry is one name in the project's box.secrets.
type SecretReviewEntry struct {
	Name     string   `json:"name"`
	Optional bool     `json:"optional"`
	Lines    []string `json:"lines"` // canonical request lines
	Hosts    []string `json:"hosts"` // the hosts those lines send it to
	// Saved, SavedHosts and Covered describe the value the owner's store holds for this project:
	// Covered is whether every host the lines need is one the value was saved for. Shares is the
	// other project folders that use the same value.
	Saved      bool     `json:"saved"`
	SavedHosts []string `json:"saved_hosts"`
	Covered    bool     `json:"covered"`
	Shares     []string `json:"shares"`
	// Approved is whether these exact lines are in the project's network approval.
	Approved bool `json:"approved"`
	// OtherProjects is every other project co:op knows whose approval already holds lines for this
	// name. Each uses its own value of the name, or none. OtherApprovals counts approvals that hold
	// the name for a folder co:op no longer knows.
	OtherProjects  []SecretOtherProject `json:"other_projects"`
	OtherApprovals int                  `json:"other_approvals"`
	// Digest is this entry as the person was shown it. A save names it and is refused when the
	// entry has changed.
	Digest string `json:"digest"`
	// Usage is how runs on this machine used the secret. A hint, and no part of the digest.
	Usage SecretUse `json:"usage"`
}

// SecretOtherProject is another project whose approval holds lines for the same secret name.
type SecretOtherProject struct {
	Path  string   `json:"path"`
	Lines []string `json:"lines"`
}

// SecretReview is the review of one project.
type SecretReview struct {
	Version  int                 `json:"version"`
	Project  string              `json:"project"`
	Secrets  []SecretReviewEntry `json:"secrets"`
	Requests []SecretRequest     `json:"requests"`
}

// secretProjectFileError is a fault in the project's own file. It is the only kind of review
// error an agent is shown: every other one describes this computer's records.
type secretProjectFileError struct{ error }

// ReviewSecrets reads the review of the project in repo.
func ReviewSecrets(cfg *config.Config, repo string) (SecretReview, error) {
	canonical, err := canonicalProjectDir(repo)
	if err != nil {
		return SecretReview{}, errors.New("this folder is not a project on this computer")
	}
	p, err := project.Load(canonical)
	if err != nil {
		return SecretReview{}, secretProjectFileError{err}
	}
	var asked project.Secrets
	if p != nil {
		asked = p.Box.Secrets
	}
	lines, err := networkstate.CanonicalSecrets(asked.Requests())
	if err != nil {
		return SecretReview{}, secretProjectFileError{err}
	}
	store, err := readSecretStore(cfg)
	if err != nil {
		return SecretReview{}, err
	}
	valueKey, err := secretProject(canonical)
	if err != nil {
		return SecretReview{}, err
	}
	names := slices.Sorted(maps.Keys(lines))
	approved, others, unknown, err := secretApprovals(cfg, canonical, names)
	if err != nil {
		return SecretReview{}, err
	}
	review := SecretReview{Version: SecretReviewVersion, Project: canonical, Secrets: []SecretReviewEntry{}}
	var usage map[string]SecretUse
	if len(lines) != 0 {
		usage = SecretUsage()
	}
	for _, name := range names {
		entry := SecretReviewEntry{
			Name: name, Optional: asked[name].Optional, Lines: lines[name], Hosts: secretHosts(lines[name]),
			SavedHosts: []string{}, Shares: []string{}, Approved: slices.Equal(approved[name], lines[name]),
			OtherProjects: append([]SecretOtherProject{}, others[name]...), OtherApprovals: unknown[name],
		}
		if store != nil {
			if at := store.valueOf(name, valueKey); at >= 0 {
				saved := store.Secrets[name][at]
				entry.Saved, entry.SavedHosts = true, slices.Clone(saved.Hosts)
				entry.Covered = !slices.ContainsFunc(entry.Hosts, func(host string) bool { return !saved.allows(host) })
				entry.Shares = slices.DeleteFunc(slices.Clone(saved.Projects), func(p string) bool { return p == valueKey || p == canonical })
			}
		}
		entry.Digest = secretEntryDigest(canonical, entry)
		entry.Usage = usage[name]
		review.Secrets = append(review.Secrets, entry)
	}
	review.Requests = SecretRequests(canonical)
	return review, nil
}

// secretReviewProjects is the projects a review names when their approval holds the same secret.
var secretReviewProjects = KnownProjectPaths

// secretApprovals reads what the approval store holds for the given secret names: this project's
// approved lines, the other known projects whose approval holds a name, and how many more
// approvals hold it for a folder co:op does not know. A store that cannot be read is an error: a
// save form must never show "no other project" because the list failed to load.
func secretApprovals(cfg *config.Config, canonical string, names []string) (approved map[string][]string, others map[string][]SecretOtherProject, unknown map[string]int, err error) {
	approved, others, unknown = map[string][]string{}, map[string][]SecretOtherProject{}, map[string]int{}
	root, err := NetworkStatePath()
	if err != nil {
		return nil, nil, nil, err
	}
	exposed, err := networkExposureRoots(cfg, RunSpec{Repo: canonical})
	if err != nil {
		return nil, nil, nil, err
	}
	store, err := networkstate.OpenExisting(root, exposed)
	if errors.Is(err, fs.ErrNotExist) {
		return approved, others, unknown, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	holders, err := store.ApprovalsWithSecrets(names)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(names) == 0 {
		return approved, others, unknown, nil
	}
	known := map[string]bool{}
	paths := []string{canonical}
	for _, path := range secretReviewProjects() {
		if path != canonical {
			paths = append(paths, path)
		}
	}
	for _, path := range paths {
		record, err := store.ApprovalAt(path)
		if err != nil || record.Approval == nil || known[record.ID] {
			continue
		}
		known[record.ID] = true
		// Another project whose file dropped a name no longer uses it: its launch leaves the
		// secret out, whatever its approval still holds. A file that cannot be read hides nothing.
		var listed project.Secrets
		read := false
		if path != canonical {
			if !slices.ContainsFunc(names, func(name string) bool {
				_, ok := record.Approval.Secrets[name]
				return ok
			}) {
				continue
			}
			if other, err := project.Load(path); err == nil {
				listed, read = other.Box.Secrets, true
			}
		}
		for _, name := range names {
			lines, ok := record.Approval.Secrets[name]
			if _, uses := listed[name]; read && !uses {
				continue
			}
			switch {
			case !ok:
			case path == canonical:
				approved[name] = lines
			default:
				others[name] = append(others[name], SecretOtherProject{Path: path, Lines: lines})
			}
		}
	}
	for _, list := range others {
		slices.SortFunc(list, func(a, b SecretOtherProject) int { return strings.Compare(a.Path, b.Path) })
	}
	for id, held := range holders {
		if known[id] {
			continue
		}
		for _, name := range held {
			unknown[name]++
		}
	}
	return approved, others, unknown, nil
}

// secretEntryDigest covers everything a save of this name depends on: the project, what it asks
// for, what is saved now, whether it is approved, and which other approvals already hold the name.
func secretEntryDigest(canonical string, entry SecretReviewEntry) string {
	entry.Digest = ""
	body, _ := json.Marshal(struct {
		Project string            `json:"project"`
		Entry   SecretReviewEntry `json:"entry"`
	}{canonical, entry})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// ErrSecretReviewChanged is a save refused because the project or the store is no longer what the
// person was shown.
var ErrSecretReviewChanged = errors.New("the project's secrets or the saved secrets changed since this form opened")

// ReviewedProject is one more project the form showed for the same secret name: its folder and
// the digest of its entry. Leave marks one the person took off the value.
type ReviewedProject struct {
	Repo, Digest string
	Leave        bool
}

// SaveReviewedSecret saves a value a person typed into a trusted form, for the project in repo and
// every project in also: after it they use one value of the name. digest is the review the form
// showed for repo, and also carries each other project's; a different review now refuses the save,
// so a value typed for one scope is never saved under another. The value repo already uses is
// replaced, for every project on it; own, or a project with none, makes a new value for exactly
// the projects named. The check and the save share the store's lock.
func SaveReviewedSecret(cfg *config.Config, repo, digest, name string, hosts []string, value []byte, own bool, also ...ReviewedProject) (replaced bool, err error) {
	if err := checkSecretValue(name, value); err != nil {
		return false, err
	}
	return changeReviewedSecret(cfg, repo, digest, name, hosts, value, own, also)
}

// SetReviewedSecretHosts changes the hosts the value repo uses may be sent to, keeps the value, and
// puts every project in also on it. It makes the same checks as a save and refuses a project with
// no saved value.
func SetReviewedSecretHosts(cfg *config.Config, repo, digest, name string, hosts []string, also ...ReviewedProject) error {
	_, err := changeReviewedSecret(cfg, repo, digest, name, hosts, nil, false, also)
	return err
}

// DropReviewedSecret deletes the value of name the project in repo uses, for every project on it,
// and reports whether there was one. The digest names those projects, so the value deleted is the
// one the person was shown.
func DropReviewedSecret(cfg *config.Config, repo, digest, name string) (found bool, err error) {
	err = changeSecretStore(cfg, false, func(store *secretStore) error {
		review, _, err := reviewedSecretEntry(cfg, ReviewedProject{Repo: repo, Digest: digest}, name)
		if err != nil {
			return err
		}
		key, err := secretProject(review.Project)
		if err != nil {
			return err
		}
		at := -1
		if store != nil {
			at = store.valueOf(name, key)
		}
		if at < 0 {
			return errSecretStoreUnchanged
		}
		found = true
		if store.Secrets[name] = slices.Delete(slices.Clone(store.Secrets[name]), at, at+1); len(store.Secrets[name]) == 0 {
			delete(store.Secrets, name)
		}
		return nil
	})
	if errors.Is(err, errSecretStoreUnchanged) {
		err = nil
	}
	return found, err
}

// reviewedSecretEntry reads a project's review now and refuses one that is not what the form showed.
func reviewedSecretEntry(cfg *config.Config, project ReviewedProject, name string) (SecretReview, int, error) {
	review, err := ReviewSecrets(cfg, project.Repo)
	if err != nil {
		return SecretReview{}, -1, err
	}
	at := slices.IndexFunc(review.Secrets, func(entry SecretReviewEntry) bool { return entry.Name == name })
	if at < 0 || project.Digest == "" || review.Secrets[at].Digest != project.Digest {
		return SecretReview{}, -1, ErrSecretReviewChanged
	}
	return review, at, nil
}

// changeReviewedSecret saves value for name, or with a nil value keeps the saved one, and sets its
// hosts. Every project the form showed must still read as it did, and every host must be one of
// theirs or one a value of theirs is saved for. A project marked Leave is taken off the value in
// the same change.
func changeReviewedSecret(cfg *config.Config, repo, digest, name string, hosts []string, value []byte, own bool, also []ReviewedProject) (replaced bool, err error) {
	hosts, err = CheckSecretTarget(name, hosts)
	if err != nil {
		return false, err
	}
	shown := append([]ReviewedProject{{Repo: repo, Digest: digest}}, also...)
	type answered struct {
		project string
		lines   []string
	}
	var answers []answered
	err = changeSecretStore(cfg, true, func(store *secretStore) error {
		// The person picks among the hosts the reviews showed. A host from anywhere else was never
		// on their screen.
		var offered, projects, leaving []string
		answers = answers[:0]
		for _, project := range shown {
			review, at, err := reviewedSecretEntry(cfg, project, name)
			if err != nil {
				return err
			}
			key, err := secretProject(review.Project)
			if err != nil {
				return err
			}
			if project.Leave {
				leaving = appendNew(leaving, key)
				continue
			}
			offered = append(append(offered, review.Secrets[at].Hosts...), review.Secrets[at].SavedHosts...)
			projects = appendNew(projects, key)
			answers = append(answers, answered{review.Project, review.Secrets[at].Lines})
		}
		if len(projects) == 0 || slices.ContainsFunc(leaving, func(key string) bool { return slices.Contains(projects, key) }) {
			return errors.New("a project cannot both use the value and leave it")
		}
		for _, host := range hosts {
			if !slices.Contains(offered, host) {
				return fmt.Errorf("the host %s is not one this project's requests for %s name, or one it is saved for", host, name)
			}
		}
		at := store.valueOf(name, projects[0])
		replaced = at >= 0 && !own
		switch {
		case value == nil && !replaced:
			return fmt.Errorf("%s has no saved value for this project; type its value to save it", name)
		case !replaced:
			at = -1
		}
		store.put(name, at, projects, func(v *storedSecret) {
			if value != nil {
				v.Value = string(value)
			}
			v.Hosts = hosts
		})
		for _, key := range leaving {
			store.detach(name, key)
		}
		return nil
	})
	if err == nil {
		for _, answer := range answers {
			answerSecretRequests(answer.project, name, answer.lines)
		}
	}
	return replaced, err
}

// A secret request is an agent saying its task needs a secret the project lists. It is a note for
// the person and nothing more: it grants nothing, names no value, and is bounded in size, count
// and age so an agent cannot fill the person's screen with it.
const (
	secretRequestsFile       = "secret-requests.json"
	secretRequestsVersion    = 1
	maxSecretRequestReason   = 200
	maxSecretRequestsProject = 8  // open at once
	maxSecretRequestsDay     = 16 // made in a day, whatever became of them
	maxSecretRequestsTotal   = 64
	secretRequestAge         = 7 * 24 * time.Hour
	secretRequestSettledAge  = 24 * time.Hour
)

// SecretRequest is one recorded request. Project and Task come from the host's own records, never
// from the agent: Task is set only for a loop's assigned task. Reason is the agent's words.
type SecretRequest struct {
	ID       string    `json:"id"`
	Project  string    `json:"project"`
	Task     string    `json:"task,omitempty"`
	Name     string    `json:"name"`
	Reason   string    `json:"reason"`
	Created  time.Time `json:"created"`
	Declined time.Time `json:"declined,omitzero"`
	Answered time.Time `json:"answered,omitzero"`
	// Lines is the request lines the project listed when the person answered. The agent is told
	// the answer only while the project still lists exactly these.
	Lines []string `json:"lines,omitempty"`
}

func (r SecretRequest) open() bool { return r.Declined.IsZero() && r.Answered.IsZero() }

type secretRequestStore struct {
	Version  int             `json:"version"`
	Requests []SecretRequest `json:"requests"`
}

func secretRequestsPath() (string, error) {
	root, err := NetworkStatePath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(root), secretRequestsFile), nil
}

func readSecretRequests(path string, now time.Time) []SecretRequest {
	var store secretRequestStore
	if ok, err := config.ReadRecord(path, &store); !ok || err != nil || store.Version != secretRequestsVersion {
		return nil
	}
	return slices.DeleteFunc(store.Requests, func(r SecretRequest) bool {
		switch {
		case !r.Declined.IsZero():
			return now.Sub(r.Declined) > secretRequestSettledAge
		case !r.Answered.IsZero():
			return now.Sub(r.Answered) > secretRequestSettledAge
		}
		return now.Sub(r.Created) > secretRequestAge
	})
}

func changeSecretRequests(change func([]SecretRequest) ([]SecretRequest, error)) error {
	path, err := secretRequestsPath()
	if err != nil {
		return err
	}
	if err := config.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	return config.WithLock(path, func() error {
		requests, err := change(readSecretRequests(path, time.Now()))
		if err != nil {
			return err
		}
		data, err := json.MarshalIndent(secretRequestStore{Version: secretRequestsVersion, Requests: requests}, "", "  ")
		if err != nil {
			return err
		}
		return config.WriteFileAtomic(path, append(data, '\n'))
	})
}

// SecretRequests is the open requests of one project, oldest first. A record that cannot be read
// has none: a request is a note, never an authority.
func SecretRequests(canonical string) []SecretRequest {
	out := []SecretRequest{}
	path, err := secretRequestsPath()
	if err != nil {
		return out
	}
	for _, request := range readSecretRequests(path, time.Now()) {
		if request.Project == canonical && request.open() {
			out = append(out, request)
		}
	}
	return out
}

// SecretRequestState is what an agent is told about a secret it asked for: only how far the
// person's decision on its own request has come. It never says what the person's store holds
// before the person has answered, so asking cannot be used to list saved names or their hosts.
type SecretRequestState string

const (
	SecretRequestWaiting  SecretRequestState = "waiting for the person"
	SecretRequestSaved    SecretRequestState = "the person saved it; the request lines wait for their approval"
	SecretRequestReady    SecretRequestState = "ready; a new run can use it"
	SecretRequestDeclined SecretRequestState = "declined by the person"
)

// RequestSecret records that an agent working in repo needs the secret name, and reports how far
// the person's decision has come. A fork asks for its project: the request is checked against the
// project's own file, the one the person reviews and coop approve reads, so a change made only in
// the fork has to land first. It refuses a name the project's box.secrets does not list: what a
// secret may be used for is always read from the project file, never from an agent.
func RequestSecret(cfg *config.Config, repo, task, name, reason string) (SecretRequestState, error) {
	if err := project.CheckSecretName(name); err != nil {
		return "", fmt.Errorf("%q %w", name, err)
	}
	reason = cleanSecretReason(reason)
	if reason == "" {
		return "", errors.New("say in one line what the secret is needed for")
	}
	fork := false
	if authority, identity, err := forkspace.ResolveProjectBinding(repo); err == nil && identity != nil {
		repo, fork = authority, true
	}
	review, err := ReviewSecrets(cfg, repo)
	if file := (secretProjectFileError{}); errors.As(err, &file) {
		return "", file.error
	}
	if err != nil {
		// Whatever is wrong with this computer's records is the person's to read, not the agent's.
		return "", errors.New("co:op could not read its secret records on this computer; tell the person which secret the work needs")
	}
	at := slices.IndexFunc(review.Secrets, func(entry SecretReviewEntry) bool { return entry.Name == name })
	if at < 0 {
		where := project.File
		if fork {
			where = "the project's own " + project.File + " (a change made only in this fork has to land first)"
		}
		return "", fmt.Errorf("%s does not list %s under box.secrets. Add it there with the request lines it is needed for, for example:\n  box:\n    secrets:\n      %s:\n        - GET https://api.example.com/**\nThen ask again", where, name, name)
	}
	entry := review.Secrets[at]
	// A box that already gets the secret can see that for itself, so saying so tells it nothing.
	if entry.Saved && entry.Covered && entry.Approved {
		return SecretRequestReady, nil
	}
	state := SecretRequestWaiting
	err = changeSecretRequests(func(requests []SecretRequest) ([]SecretRequest, error) {
		open, today := 0, 0
		for _, request := range requests {
			if request.Project != review.Project {
				continue
			}
			if request.open() {
				open++
			}
			if time.Since(request.Created) < 24*time.Hour {
				today++
			}
		}
		for _, request := range requests {
			if request.Project != review.Project || request.Name != name {
				continue
			}
			switch {
			case !request.Declined.IsZero():
				state = SecretRequestDeclined
			case request.Answered.IsZero():
				// Open already. Its first reason stays: a card the person reads never changes.
			case slices.Equal(request.Lines, entry.Lines):
				state = SecretRequestSaved
			default:
				// Answered for other lines than the file lists now: that answer says nothing about
				// these, so this is a new request and the store is not consulted.
				continue
			}
			return requests, nil
		}
		if open >= maxSecretRequestsProject || today >= maxSecretRequestsDay || len(requests) >= maxSecretRequestsTotal {
			return nil, errors.New("too many secret requests are waiting for the person; wait for an answer")
		}
		id := make([]byte, 8)
		if _, err := rand.Read(id); err != nil {
			return nil, err
		}
		return append(requests, SecretRequest{
			ID: hex.EncodeToString(id), Project: review.Project, Task: task, Name: name, Reason: reason, Created: time.Now().UTC(),
		}), nil
	})
	if err != nil && !strings.HasPrefix(err.Error(), "too many") {
		return "", errors.New("co:op could not record the request; tell the person which secret the work needs")
	}
	return state, err
}

// DeclineSecretRequest marks one open request declined. It reports whether the request existed.
func DeclineSecretRequest(id string) (bool, error) {
	found := false
	err := changeSecretRequests(func(requests []SecretRequest) ([]SecretRequest, error) {
		for i := range requests {
			if requests[i].ID == id && requests[i].open() {
				requests[i].Declined, found = time.Now().UTC(), true
			}
		}
		return requests, nil
	})
	return found, err
}

// answerSecretRequests marks a project's open requests for a name answered once the person saved
// the value, with the lines the project listed then. Best effort: a request left open ages out.
func answerSecretRequests(canonical, name string, lines []string) {
	path, err := secretRequestsPath()
	mine := func(r SecretRequest) bool { return r.Project == canonical && r.Name == name && r.open() }
	if err != nil || !slices.ContainsFunc(readSecretRequests(path, time.Now()), mine) {
		return
	}
	_ = changeSecretRequests(func(requests []SecretRequest) ([]SecretRequest, error) {
		for i := range requests {
			if mine(requests[i]) {
				requests[i].Answered, requests[i].Lines = time.Now().UTC(), slices.Clone(lines)
			}
		}
		return requests, nil
	})
}

// cleanSecretReason makes an agent's reason one bounded line of visible text: a control, direction
// or other unprinted character becomes a space, and a combining mark, which can stack over the
// rows around it, is dropped.
func cleanSecretReason(reason string) string {
	reason = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case unicode.In(r, unicode.Mn, unicode.Me):
			return -1
		case !unicode.IsPrint(r):
			return ' '
		}
		return r
	}, reason)), " ")
	if runes := []rune(reason); len(runes) > maxSecretRequestReason {
		reason = string(runes[:maxSecretRequestReason])
	}
	return reason
}

// SecretReviewFiles are the machine-wide files a secret review reads beside the project's own: the
// saved secrets, the open requests and the usage counts. A watcher stamps them to see a review change.
func SecretReviewFiles(cfg *config.Config) []string {
	files := []string{secretStorePath(cfg)}
	if path, err := secretRequestsPath(); err == nil {
		files = append(files, path)
	}
	if path, err := usagePath(secretUsageFile); err == nil {
		files = append(files, path)
	}
	return files
}
