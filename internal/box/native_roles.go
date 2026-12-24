package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// Only home/ is mounted. The owner, accepted definitions and saved proposals
// live beside it. In particular, upgrading never endorses files found in home/.
type nativeRoles struct {
	Owner nativeHomeOwner
	Files map[string][]byte
	// A loose file stays where its author put it, even after a refusal.
	Seen      map[string]string
	LastDraft string
}

type roleDraft struct {
	Owner nativeHomeOwner
	Base  map[string]string
	Files map[string][]byte
}

type roleHome struct {
	cfg      *config.Config
	owner    nativeHomeOwner
	parts    []string
	dir, sub string
}

func personalRoleHome(cfg *config.Config, d historyDomain, provider, account string, editor bool) roleHome {
	a, _ := agents.Get(provider)
	sub := strings.TrimPrefix(a.NativeSubagents().HomeDir, agents.HomeDir(provider)+"/")
	if account == "" {
		account = config.DefaultProfile
	}
	parts := []string{provider, "native-homes", account, d.key()}
	if editor {
		account = ""
		parts = []string{provider, "acp-homes", d.key()}
	}
	return roleHome{cfg, d.owner(provider, account, editor), parts, filepath.Join(cfg.ConfigDir, filepath.Join(parts...)), sub}
}

const approvedRoleFile = "approved-roles.json"

// read is also used on the launch path. Atomic replacement lets launches
// carry on with the last approved version while a person reads a review.
func (h roleHome) read() (nativeRoles, error) {
	var roles nativeRoles
	found, err := config.ReadRecord(filepath.Join(h.dir, approvedRoleFile), &roles)
	if err != nil {
		return roles, err
	}
	if found && (roles.Owner != h.owner || roles.Files == nil || roles.Seen == nil) {
		return roles, errors.New("invalid or mismatched personal role record")
	}
	if !found {
		roles = nativeRoles{Owner: h.owner, Files: make(map[string][]byte), Seen: make(map[string]string)}
	}
	return roles, nil
}

func (h roleHome) update(ctx context.Context, f func(*accountAuthorityRoot, nativeRoles) error) error {
	if !h.owner.ACP {
		release, err := lockAccountHomes(ctx, HistoryAccountRoot(h.cfg, h.owner.Provider, h.owner.Account), false)
		if err != nil {
			return err
		}
		defer release()
	}
	root, err := openPrivateAccountTree(h.cfg.ConfigDir, h.parts...)
	if err != nil {
		return err
	}
	defer root.close()
	lock, err := root.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	var owner nativeHomeOwner
	ok, err := config.ReadRecord(filepath.Join(root.path, "owner.json"), &owner)
	if err != nil {
		return err
	}
	if !ok || owner != h.owner {
		return ErrHostFilesChanged
	}
	roles, err := h.read()
	if err != nil {
		return err
	}
	return f(root, roles)
}

func roleHash(data []byte, exists bool) string {
	if !exists {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Never interpret a partial listing as a deletion. Role folders can contain
// groups of definitions, so keep their relative names in the private copy.
func readRoleFiles(root *os.File) (map[string][]byte, error) {
	out := map[string][]byte{}
	count, total := 0, 0
	var visit func(*os.File, string, int) error
	visit = func(dir *os.File, prefix string, depth int) error {
		if depth > maxHostFileDepth {
			return errors.New("personal role folders are too deeply nested")
		}
		entries, err := dir.ReadDir(maxOwnAgentFiles + 1)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		count += len(entries)
		if count > maxOwnAgentFiles {
			return fmt.Errorf("more than %d personal role entries", maxOwnAgentFiles)
		}
		for _, entry := range entries {
			name := entry.Name()
			if !utf8.ValidString(name) {
				return errors.New("a personal role name is not UTF-8")
			}
			path := filepath.Join(prefix, name)
			if entry.IsDir() {
				child, err := safefile.OpenDir(dir, name)
				if err != nil {
					return err
				}
				err = visit(child, path, depth+1)
				child.Close()
				if err != nil {
					return err
				}
				continue
			}
			data, err := safefile.ReadRegular(dir, name, maxOwnAgentFileBytes)
			if err != nil {
				return fmt.Errorf("read personal role %q: %w", path, err)
			}
			total += len(data)
			if total > 8<<20 {
				return errors.New("personal roles exceed 8 MiB")
			}
			out[path] = data
		}
		return nil
	}
	return out, visit(root, "", 0)
}

func (h roleHome) loose() (map[string][]byte, error) {
	root, err := safefile.OpenRoot(filepath.Join(h.dir, "home"))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir, err := safefile.OpenDir(root, h.sub)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return readRoleFiles(dir)
}

// Save only changes from this launch. Each box gets its own proposal, including
// when another box saved first or the owner approved a newer definition.
func (h roleHome) save(ctx context.Context, before nativeRoles, dir string) error {
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	after, err := readRoleFiles(root)
	if err != nil {
		return err
	}
	draft := roleDraft{h.owner, map[string]string{}, map[string][]byte{}}
	for path, data := range after {
		if old, ok := before.Files[path]; !ok || !bytes.Equal(old, data) {
			draft.Base[path] = roleHash(old, ok)
			draft.Files[path] = data
		}
	}
	for path, old := range before.Files {
		if _, ok := after[path]; !ok {
			draft.Base[path] = roleHash(old, true)
		}
	}
	if len(draft.Base) == 0 {
		return nil
	}
	body, err := json.Marshal(draft)
	if err != nil {
		return err
	}
	return h.update(ctx, func(root *accountAuthorityRoot, _ nativeRoles) error {
		return writeAccountPrivate(root, "role-draft-"+randid.Hex(8)+".json", body)
	})
}

type roleReview struct {
	home  roleHome
	id    string
	draft roleDraft
}

func (h roleHome) review(repo string, roles nativeRoles) (HostFilesReview, error) {
	r := HostFilesReview{Repo: repo}
	source := &roleReview{home: h}
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return r, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "role-draft-") && strings.HasSuffix(e.Name(), ".json") {
			if e.Name() == roles.LastDraft {
				continue
			}
			source.id = e.Name()
			found, err := config.ReadRecord(filepath.Join(h.dir, e.Name()), &source.draft)
			if err != nil {
				return r, err
			}
			if !found || source.draft.Owner != h.owner || len(source.draft.Base) == 0 {
				return r, ErrHostFilesChanged
			}
			break
		}
	}
	if source.id == "" {
		files, err := h.loose()
		if err != nil {
			// A damaged legacy folder must neither suggest deletions nor block
			// approval of unrelated access. Preserve every original in place.
			key := roleHash([]byte(err.Error()), true)
			if roles.Seen["."] != key {
				r.roles = source
				r.Changes = []HostFileChange{{Path: h.sub, Box: "roles-" + roleHash([]byte(h.dir), true), Origin: h.owner.Provider,
					Operation: "modify", CandidateSHA256: key, Trigger: "Personal roles from an earlier session",
					Refused: "Could not read the complete folder. Existing roles are unchanged. " + err.Error()}}
			}
			return r, nil
		}
		source.draft = roleDraft{h.owner, map[string]string{}, map[string][]byte{}}
		for path, data := range files {
			if roles.Seen[path] != roleHash(data, true) {
				old, ok := roles.Files[path]
				source.draft.Base[path] = roleHash(old, ok)
				source.draft.Files[path] = data
			}
		}
		for path, seen := range roles.Seen {
			if path == "." {
				continue
			}
			if _, ok := files[path]; !ok && seen != "" {
				if old, ok := roles.Files[path]; ok {
					source.draft.Base[path] = roleHash(old, true)
				}
			}
		}
	}
	origin := h.owner.Provider + " account " + h.owner.Account
	if h.owner.ACP {
		origin = h.owner.Provider + " editor sessions (all accounts)"
	}
	id, err := json.Marshal([]any{h.owner, source.id, h.dir})
	if err != nil {
		return r, err
	}
	key := "roles-" + roleHash(id, true)
	for _, path := range slices.Sorted(maps.Keys(source.draft.Base)) {
		old, exists := roles.Files[path]
		data, present := source.draft.Files[path]
		change := HostFileChange{Box: key, Path: filepath.Join(h.sub, path), Origin: origin,
			Trigger: "Personal role for future " + origin + " in this project", Operation: "modify",
			BaseSHA256: roleHash(old, exists), CandidateSHA256: roleHash(data, present)}
		if exists {
			change.BaseMode = 0600
		} else {
			change.Operation = "create"
		}
		if present {
			change.Mode = 0600
		} else {
			change.Operation = "delete"
		}
		if source.draft.Base[path] != change.BaseSHA256 {
			change.Conflict = "another version was accepted after this box started"
		}
		change.Diff, change.Refused = hostFileDiff(old, data, &change)
		r.Changes = append(r.Changes, change)
	}
	if r.Pending() {
		r.roles = source
	}
	return r, nil
}

// ReviewApprovalFiles keeps checkout changes and private provider changes in
// separate transactions. The displayed group has its own answer and digest.
func ReviewApprovalFiles(cfg *config.Config, repo string) (HostFilesReview, error) {
	normal, err := ReviewHostFiles(repo)
	if err != nil || normal.Pending() || cfg == nil || cfg.ConfigDir == "" {
		return normal, err
	}
	return reviewPersonalRoles(cfg, normal.Repo)
}

// PendingApprovalFilePaths also covers role-only reviews when no checkout
// files await an answer. Avoid constructing full checkout diffs on status.
func PendingApprovalFilePaths(cfg *config.Config, repo string) ([]string, error) {
	paths, err := PendingHostFilePaths(repo)
	if err != nil || len(paths) != 0 || cfg == nil || cfg.ConfigDir == "" {
		return paths, err
	}
	review, err := reviewPersonalRoles(cfg, hostFilesProject(repo))
	for _, change := range review.Changes {
		paths = append(paths, change.Path)
	}
	return paths, err
}

func reviewPersonalRoles(cfg *config.Config, repo string) (HostFilesReview, error) {
	normal := HostFilesReview{Repo: repo}
	d, err := resolveHistory(repo)
	if err != nil {
		return normal, err
	}
	for _, provider := range agents.Names() {
		homes := []roleHome{personalRoleHome(cfg, d, provider, "", true)}
		accounts, err := os.ReadDir(filepath.Join(cfg.ConfigDir, provider, "native-homes"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return normal, err
		}
		for _, entry := range accounts {
			if entry.IsDir() && accountNameValid(entry.Name()) {
				homes = append(homes, personalRoleHome(cfg, d, provider, entry.Name(), false))
			}
		}
		for _, h := range homes {
			var owner nativeHomeOwner
			found, err := config.ReadRecord(filepath.Join(h.dir, "owner.json"), &owner)
			if err != nil {
				return normal, err
			}
			if !found || owner != h.owner {
				continue
			}
			roles, err := h.read()
			if err != nil {
				return normal, err
			}
			group, err := h.review(normal.Repo, roles)
			if err != nil || group.Pending() {
				return group, err
			}
		}
	}
	return normal, nil
}

func (r HostFilesReview) PersonalRoles() bool { return r.roles != nil }

func (r HostFilesReview) answerRoles(ctx context.Context, yes bool) (HostFilesResult, error) {
	h := r.roles.home
	var result HostFilesResult
	err := h.update(ctx, func(root *accountAuthorityRoot, roles nativeRoles) error {
		d, err := resolveHistory(r.Repo)
		if err != nil {
			return err
		}
		if d.owner(h.owner.Provider, h.owner.Account, h.owner.ACP) != h.owner {
			return ErrHostFilesChanged
		}
		current, err := h.review(r.Repo, roles)
		if err != nil {
			return err
		}
		if !current.Pending() || current.Digest() != r.Digest() {
			return ErrHostFilesChanged
		}
		proposal := current.roles
		for _, c := range current.Changes {
			if c.Path == h.sub && c.Refused != "" {
				roles.Seen["."] = c.CandidateSHA256
				continue
			}
			path := strings.TrimPrefix(c.Path, h.sub+"/")
			data, present := proposal.draft.Files[path]
			if proposal.id == "" {
				if present {
					roles.Seen[path] = c.CandidateSHA256
				} else {
					delete(roles.Seen, path)
				}
			}
			if !yes || !c.Applicable() {
				continue
			}
			if present {
				roles.Files[path] = data
			} else {
				delete(roles.Files, path)
			}
			result.Published = append(result.Published, c.Path)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// A crash after committing the last answer can leave its draft in
		// place. Finish that rename before replacing the recovery marker.
		if roles.LastDraft != "" {
			if err := retireRoleDraft(root.path, roles.LastDraft); err != nil {
				return err
			}
		}
		if yes {
			if err := validatePersonalRoles(root.path, roles.Files); err != nil {
				return err
			}
		}
		roles.LastDraft = proposal.id
		body, err := json.Marshal(roles)
		if err != nil {
			return err
		}
		if err := writeAccountPrivate(root, approvedRoleFile, body); err != nil {
			return err
		}
		if proposal.id != "" {
			// The atomic answer above is authoritative even if archival needs a retry.
			kept := filepath.Join(root.path, "kept-"+proposal.id)
			if err := retireRoleDraft(root.path, proposal.id); err != nil {
				kept = filepath.Join(root.path, proposal.id)
			}
			if len(result.Published) != len(current.Changes) {
				result.Kept = append(result.Kept, kept)
			}
		}
		return nil
	})
	if err != nil {
		return HostFilesResult{}, err
	}
	return result, nil
}

func retireRoleDraft(dir, id string) error {
	if !accountNameValid(id) || !strings.HasPrefix(id, "role-draft-") {
		return errors.New("invalid role draft name")
	}
	err := os.Rename(filepath.Join(dir, id), filepath.Join(dir, "kept-"+id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Independent drafts can together exceed the listing limit or put a file
// where another one needs a directory. Check the merged names on this disk.
func validatePersonalRoles(parent string, files map[string][]byte) error {
	dir, err := os.MkdirTemp(parent, "check-roles-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := seedRoleFiles(dir, files); err != nil {
		return err
	}
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	_, err = readRoleFiles(root)
	return err
}

func roleNames(files map[string][]byte) []string { return slices.Sorted(maps.Keys(files)) }

func selectedRoleHome(cfg *config.Config, spec RunSpec, name string) (roleHome, error) {
	d, err := resolveHistory(spec.Repo)
	if err != nil {
		return roleHome{}, err
	}
	h := personalRoleHome(cfg, d, name, cfg.ActiveProfile(name), spec.ShareACPSessions && name == runPrimary(spec))
	home, err := cfg.NativeHome(name)
	if err != nil {
		return roleHome{}, err
	}
	if home != filepath.Join(h.dir, "home") || !filepath.IsLocal(h.sub) || h.sub == "." {
		return roleHome{}, errors.New("personal role target does not match the selected home")
	}
	root, err := safefile.OpenRoot(home)
	if err != nil {
		return roleHome{}, err
	}
	defer root.Close()
	dir, err := safefile.OpenDir(root, h.sub)
	if err == nil {
		dir.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return roleHome{}, fmt.Errorf("personal roles need a directory at %s: %w", filepath.Join(home, h.sub), err)
	}
	return h, nil
}

func seedRoleFiles(dir string, files map[string][]byte) error {
	for _, path := range roleNames(files) {
		if !filepath.IsLocal(path) || filepath.Clean(path) != path || path == "." {
			return errors.New("invalid personal role path")
		}
		target := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.Write(files[path])
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

// The run removes individual temporary directories and then their parent.
// Neither cleanup may remove the only copy of an unsaved edit.
func (h roleHome) finish(before nativeRoles, dir string, dirs *[]string, retain *bool) error {
	err := h.save(context.Background(), before, dir)
	if err == nil {
		return nil
	}
	kept, moveErr := h.recover(dir)
	if moveErr != nil {
		kept = dir
		*retain = true
		*dirs = slices.DeleteFunc(*dirs, func(path string) bool { return path == dir })
	}
	return fmt.Errorf("save changes to personal roles for %s: %w. Check the saved files at %s", h.owner.Provider, errors.Join(err, moveErr), kept)
}

// A failed scan must not discard the only edited copy. Move the whole tree
// outside the launch's cleanup scope without traversing any of its entries.
func (h roleHome) recover(dir string) (string, error) {
	id := "role-recovery-" + randid.Hex(8)
	dest := filepath.Join(h.dir, id)
	if err := os.Rename(dir, dest); err == nil {
		return dest, nil
	}
	// Runfiles may be on a different device from the account.
	state, err := config.StateHome()
	if err != nil {
		return "", err
	}
	parent := filepath.Join(state, "coop", "role-recovery")
	if err := config.EnsurePrivateDir(parent); err != nil {
		return "", err
	}
	dest = filepath.Join(parent, id)
	return dest, os.Rename(dir, dest)
}
