package box

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
	"go.yaml.in/yaml/v3"
)

type serviceGitBind struct {
	rel, target string
	writable    bool
}

// Record the resolved bind, not the text supplied by the project. Defer
// spelling expansion and file reads to active Docker services using mounts.
func (p *shadowPlan) gitTargets(name, rel, target string, writable bool, profile fsfilter.Profile) {
	rel = fsfilter.NormalizeName(filepath.ToSlash(rel), profile)
	switch rel {
	case ".", ".git", ".git/config", ".git/hooks":
		if p.gitMounts == nil {
			p.gitMounts = map[string][]serviceGitBind{}
		}
		p.gitMounts[name] = append(p.gitMounts[name], serviceGitBind{rel, path.Clean(target), writable})
	}
}

type serviceGitTarget struct {
	leaf     string
	readOnly bool
}

// A host editor can replace config underneath a nested file bind. Replace the
// entire Git directory at its original location, including folding aliases.
// A direct config or hooks bind gets its own top-level source. A subsequent
// start must never resolve a subpath of a service-writable directory.
func serviceGitTargets(repo string, binds []serviceGitBind, files gitLeaves, volumes []any, decoys []serviceDecoy) map[string]serviceGitTarget {
	targets := map[string]serviceGitTarget{}
	if files.parent == (fileIdentity{}) {
		return targets
	}
	covered := map[string]bool{}
	for _, vol := range volumes {
		dst, _ := serviceVolumeTargetAccess(vol)
		if raw, ok := vol.(string); ok && dst == "" && path.IsAbs(raw) {
			dst = raw
		}
		if dst != "" {
			covered[path.Clean(dst)] = true
		}
	}
	blocked := map[string]bool{}
	for _, d := range decoys {
		blocked[path.Clean(d.target)] = true
	}
	for _, bind := range binds {
		if blocked[bind.target] || !bind.writable {
			continue
		}
		switch bind.rel {
		case ".", ".git":
			if bind.rel == ".git" {
				targets[bind.target] = serviceGitTarget{".git", false}
				continue
			}
			for _, dir := range gitSpellings(filepath.Join(repo, ".git"), ".git") {
				target := path.Join(bind.target, dir)
				if !covered[target] && !blocked[target] {
					targets[target] = serviceGitTarget{".git", false}
				}
			}
		case ".git/config":
			if files.config.id != (fileIdentity{}) {
				targets[bind.target] = serviceGitTarget{"config", true}
			}
		case ".git/hooks":
			if files.hooks.id != (fileIdentity{}) {
				targets[bind.target] = serviceGitTarget{"hooks", files.hooks.hidden}
			}
		}
	}
	return targets
}

// Hash only host inputs. A service can edit its own store but cannot supply
// the contents of the next generation or an admission label.
func serviceGitInputs(repo, name string, raw []byte, files gitLeaves, targets map[string]serviceGitTarget, tmp string) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "v2 %q %x %v\n", name, sha256.Sum256(raw), files)
	wanted := map[string]bool{}
	for _, dst := range slices.Sorted(maps.Keys(targets)) {
		t := targets[dst]
		fmt.Fprintf(h, "%q %v\n", dst, t)
		wanted[t.leaf] = true
	}
	if wanted[".git"] || wanted["config"] {
		var body []byte
		mode := os.FileMode(0444)
		if files.config.id != (fileIdentity{}) && !files.config.hidden {
			var pinned gitConfigMount
			plain := ""
			var err error
			body, _, err = (gitConfigView{}).readLimit(repo, &plain, &pinned, maxRawGitConfig)
			if err != nil {
				return "", err
			}
			if pinned.file != files.config.id || pinned.parent != files.parent {
				return "", errors.New("the service Git config must be a single regular file")
			}
			mode = pinned.mode | 0400
		}
		fmt.Fprintf(h, "config %o %x\n", mode, sha256.Sum256(body))
		if tmp != "" && (files.config.id != (fileIdentity{}) || wanted["config"]) {
			for _, part := range []string{".git", "config"} {
				if !wanted[part] {
					continue
				}
				dst := filepath.Join(tmp, part)
				if part == ".git" {
					dst = filepath.Join(dst, "config")
				}
				if err := os.WriteFile(dst, body, 0600); err != nil {
					return "", err
				}
				if err := os.Chmod(dst, mode|0200); err != nil {
					return "", err
				}
			}
		}
	}
	if wanted[".git"] || wanted["hooks"] {
		dst := ""
		if tmp != "" {
			dst = filepath.Join(tmp, "hooks")
			if err := os.Mkdir(dst, 0700); err != nil {
				return "", err
			}
		}
		if files.hooks.id != (fileIdentity{}) && !files.hooks.hidden {
			hidden := NewShadowDecider(repo)
			if err := copyHookFolder(repo, ".git/hooks", dst, func(file string) bool {
				skip, err := hidden(path.Join(".git/hooks", file))
				return skip || err != nil
			}, h); err != nil {
				fmt.Fprintln(h, "hooks unavailable")
				if tmp != "" {
					ui.Warn("Could not copy the project’s Git hooks. The service gets an empty private hooks folder.")
					if err := os.RemoveAll(dst); err != nil {
						return "", err
					}
					if err := os.Mkdir(dst, 0700); err != nil {
						return "", err
					}
				}
			}
		}
		if tmp != "" {
			if err := os.Chmod(dst, files.hooks.mode.Perm()|0700); err != nil {
				return "", err
			}
			if wanted[".git"] {
				gitHooks := filepath.Join(tmp, ".git", "hooks")
				if wanted["hooks"] {
					if err := os.CopyFS(gitHooks, os.DirFS(dst)); err != nil {
						return "", err
					}
				} else if err := os.Rename(dst, gitHooks); err != nil {
					return "", err
				}
			}
		}
	}
	if checkoutGitLeaves(repo) != files {
		return "", errors.New("the Git inputs changed while preparing services, retry")
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func serviceGitSnapshot(ctx context.Context, repo string, targets map[string]serviceGitTarget) (*forkspace.ServiceGitSnapshot, error) {
	for _, t := range targets {
		if t.leaf == ".git" {
			if !(gitConfigView{}).visible(repo, resolved{final: ".git"}) {
				return nil, nil
			}
			if _, err := os.Lstat(filepath.Join(repo, ".git", "HEAD")); os.IsNotExist(err) {
				// An incomplete checkout may already contain a config or hooks.
				return nil, nil
			}
			return forkspace.SnapshotServiceGit(ctx, repo)
		}
	}
	return nil, nil
}

// A fast join first tries the kernel label. Only the private-mount label
// depends on the staged files, branches and hooks. Derive that label from
// the actual seeds on creation, and from host inputs alone on a join.
func serviceGitDefinition(base string, inputs map[string]string) string {
	h := sha256.New()
	fmt.Fprintf(h, "private-git %s\n", base)
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		fmt.Fprintf(h, "%q %s\n", name, inputs[name])
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func privateGitDefinition(ctx context.Context, base, repo, file string, raw []byte, services []string) (string, error) {
	plans := &shadowPlans{}
	plan := plans.lookup(repo, file, raw)
	if plan.err != nil {
		return "", plan.err
	}
	if len(plan.gitMounts) == 0 {
		return "", nil
	}
	var doc composeDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return "", err
	}
	decoys := plan.decoys
	if approval := plans.approval(repo, file, raw); approval.uncovers() {
		decoys, _ = keepDecoysOutside(decoys, approval)
	}
	inputs := map[string]string{}
	for _, name := range services {
		if len(plan.gitMounts[name]) == 0 {
			continue
		}
		files := checkoutGitLeaves(repo)
		targets := serviceGitTargets(repo, plan.gitMounts[name], files, doc.Services[name].Volumes, decoys[name])
		if len(targets) == 0 {
			continue
		}
		input, err := serviceGitInputs(repo, name, raw, files, targets, "")
		if err != nil {
			return "", err
		}
		snapshot, err := serviceGitSnapshot(ctx, repo, targets)
		if err != nil {
			return "", err
		}
		if snapshot != nil {
			input += snapshot.Fingerprint
			if err := snapshot.Close(); err != nil {
				return "", err
			}
		}
		inputs[name] = input
	}
	if len(inputs) == 0 {
		return "", nil
	}
	return serviceGitDefinition(base, inputs), nil
}

// Joining a live service or restarting its container keeps the original
// store. A new Compose creation must never receive another container's
// writable settings or hooks, even with identical host inputs.
func (s *serviceGitStore) seed(ctx context.Context, repo, name string, raw []byte, files gitLeaves, targets map[string]serviceGitTarget) (string, error) {
	tmp, err := privateTempDirUnder(s.root, repo, "session-")
	if err != nil {
		return "", err
	}
	full := slices.ContainsFunc(slices.Collect(maps.Values(targets)), func(t serviceGitTarget) bool { return t.leaf == ".git" })
	snapshot, err := serviceGitSnapshot(ctx, repo, targets)
	if err != nil {
		return "", err
	}
	if snapshot != nil {
		defer snapshot.Close()
		if err := snapshot.CopyTo(ctx, tmp); err != nil {
			return "", err
		}
		// Apply project exclusions to generated module settings and refs,
		// too. At this point the new store contains no links or writers.
		hidden := NewShadowDecider(repo)
		err = filepath.WalkDir(filepath.Join(tmp, ".git"), func(file string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name, err := filepath.Rel(tmp, file)
			if err != nil {
				return err
			}
			skip, err := hidden(filepath.ToSlash(name))
			if err != nil || !skip {
				return err
			}
			if name == ".git" {
				return errors.New("the service Git directory became hidden, retry")
			}
			if err := os.RemoveAll(file); err != nil {
				return err
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		})
		if err != nil {
			return "", err
		}
	} else if full {
		if err := os.Mkdir(filepath.Join(tmp, ".git"), 0700); err != nil {
			return "", err
		}
	}
	input, err := serviceGitInputs(repo, name, raw, files, targets, tmp)
	if err != nil {
		return "", err
	}
	if snapshot != nil {
		input += snapshot.Fingerprint
	}
	if s.inputs == nil {
		s.inputs = map[string]string{}
	}
	s.inputs[name] = input
	if full {
		if err := saveServiceGitBase(ctx, tmp); err != nil {
			return "", err
		}
	}
	return tmp, nil
}

func (s *serviceFilesystemStart) mountServiceGit(ctx context.Context, rt runtime.Runtime, repo, dir string, raw []byte, selected []string, plan shadowPlan, decoys map[string][]serviceDecoy) error {
	scope, _ := ctx.Value(isolatedServiceParentKey{}).(gateMountScope)
	if g, _ := ctx.Value(gateServiceKey{}).(*GateCheckout); g != nil || scope.disposable || !rt.IsDocker() || len(plan.gitMounts) == 0 {
		return nil
	}
	var doc composeDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return err
	}
	names, err := activeServiceNames(doc, selected)
	if err != nil {
		return err
	}
	var b strings.Builder
	var upBase string
	for _, name := range names {
		binds := plan.gitMounts[name]
		if len(binds) == 0 {
			continue
		}
		files := checkoutGitLeaves(repo)
		targets := serviceGitTargets(repo, binds, files, doc.Services[name].Volumes, decoys[name])
		if len(targets) == 0 {
			continue
		}
		if s.git == nil {
			if len(s.args) < 3 || s.args[1] != "-p" {
				return errors.New("missing Compose project for service Git mounts")
			}
			s.git, err = openServiceGitStore(ctx, rt, s.args[2], true)
			if err != nil {
				return err
			}
			if err := s.git.reap(ctx); err != nil {
				return err
			}
			upBase, s.git.matched = s.git.matchUp(ctx, repo, raw, names, s.args)
			if s.git.matched {
				return nil
			}
			b.WriteString("services:\n")
		}
		source, err := s.git.seed(ctx, repo, name, raw, files, targets)
		if err != nil {
			return fmt.Errorf("prepare Git mounts for service %q: %w", name, err)
		}
		fmt.Fprintf(&b, "  %s:\n    volumes:\n", strconv.Quote(name))
		for _, target := range slices.Sorted(maps.Keys(targets)) {
			t := targets[target]
			fmt.Fprintf(&b, "      - type: bind\n        source: %q\n        target: %q\n        read_only: %t\n        bind: {create_host_path: false}\n", composeLiteral(filepath.Join(source, t.leaf)), composeLiteral(target), t.readOnly)
			if b.Len() > maxResolvedServiceConfigBytes {
				return errors.New("service Git covers exceed the Compose configuration limit")
			}
		}
	}
	if b.Len() == 0 {
		return nil
	}
	file := filepath.Join(dir, "coop-compose-git.yml")
	if err := os.WriteFile(file, []byte(b.String()), 0400); err != nil {
		return err
	}
	s.args = append(s.args, "-f", file)
	label, base := serviceGitLabel, upBase
	if plans := shadowPlansFrom(ctx); base == "" && plans != nil {
		plans.mu.Lock()
		base, names = plans.gitBase, plans.gitNames
		plans.mu.Unlock()
		label = serviceDefinitionLabel
	}
	if base != "" {
		var labels strings.Builder
		labels.WriteString("services:\n")
		stamp := serviceGitDefinition(base, s.git.inputs)
		for _, name := range names {
			fmt.Fprintf(&labels, "  %s:\n", strconv.Quote(name))
			labels.WriteString(serviceLabelsYAML(map[string]string{label: stamp}))
		}
		override := filepath.Join(dir, "coop-compose-git-labels.yml")
		if err := os.WriteFile(override, []byte(labels.String()), 0400); err != nil {
			return err
		}
		s.args = append(s.args, "-f", override)
	}
	return nil
}
