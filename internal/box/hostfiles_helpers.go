package box

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"

	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// A setting can start a program that is unchanged in the proposal folder.
// Bind the review to what the project path names, even if it is absent or
// ignored by Git. Keep the evidence inside the host, out of the review JSON.
type hostHelper struct {
	Name, Resolved, Links, SHA256 string
	Mode                          os.FileMode
}

func hostLinkChain(root *os.File, links []string) (string, error) {
	var chain string
	for _, link := range links {
		dir, leaf, err := openParentAt(root, link, false)
		if err != nil {
			return "", err
		}
		target, err := safefile.ReadLink(dir, leaf)
		dir.Close()
		if err != nil {
			return "", err
		}
		chain += link + "\x00" + target + "\x00"
	}
	return chain, nil
}

func readHostHelper(root *os.File, name string, hidden []string, verify bool) (hostHelper, error) {
	h := hostHelper{Name: name, Resolved: name}
	tree := hostFileTree{root: root.Name()}
	at := tree.resolve(name)
	if !at.ok || at.blocked != "" {
		return h, ErrHostFilesChanged
	}
	h.Resolved = path.Join(append([]string{at.final}, at.missing...)...)
	// Even a held setting must keep every proposed program in its group.
	// Resolve aliases for grouping, but only read programs we could publish.
	if !verify {
		return h, nil
	}
	if slices.Contains(hidden, name) || slices.Contains(hidden, h.Resolved) {
		return h, ErrHostFilesChanged
	}
	chain, err := hostLinkChain(root, at.links)
	if err != nil {
		return h, err
	}
	h.Links = chain
	file, err := safefile.OpenRegular(root, filepath.FromSlash(h.Resolved))
	if errors.Is(err, os.ErrNotExist) && len(at.missing) > 0 {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return h, err
	}
	// Stream large local tools instead of loading an executable into a diff.
	const maxHelperBytes = 64 << 20
	if info.Size() > maxHelperBytes {
		return h, safefile.ErrTooLarge
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(file, info.Size()+1))
	if err != nil {
		return h, err
	}
	now, err := file.Stat()
	if err != nil || n != info.Size() || now.Size() != n || now.Mode() != info.Mode() || !now.ModTime().Equal(info.ModTime()) {
		return h, ErrHostFilesChanged
	}
	h.Mode = info.Mode().Perm()
	h.SHA256 = hex.EncodeToString(hash.Sum(nil))
	return h, nil
}

func (c *HostFileChange) readHelpers(root *os.File, commands hostsurface.ClaudeCommands, manifest hostFilesManifest) {
	var names []string
	for _, target := range commands.Targets {
		if rel, ok := projectRelative(root.Name(), target); ok {
			names = append(names, rel)
		}
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		h, err := readHostHelper(root, name, manifest.Hidden, c.Applicable())
		if err != nil && c.Applicable() {
			c.hold("a program named by these settings cannot be verified in this project: " + name)
		}
		c.helpers = append(c.helpers, h)
	}
}

func (c *HostFileChange) hold(why string) {
	c.held, c.heldReason = true, true
	c.Conflict = why
}

// A negative answer still names the proposed file. A positive answer also
// depends on the exact local programs that the reviewed command can start.
func (c HostFileChange) approvalKey() string {
	if len(c.helpers) == 0 {
		return c.key()
	}
	body, _ := json.Marshal([]any{c.key(), c.helpers})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// First propagate holds through the dependency group in both directions.
// Only a complete group participates in publication, helpers before settings.
func orderHostHelpers(changes []HostFileChange) []int {
	byPath := map[string][]int{}
	for i, c := range changes {
		key := hostsurface.Key(c.Path)
		byPath[key] = append(byPath[key], i)
	}
	related := make([][]int, len(changes))
	order := make([]int, 0, len(changes))
	visiting, done := make([]bool, len(changes)), make([]bool, len(changes))
	var visit func(int)
	visit = func(i int) {
		if done[i] {
			return
		}
		if visiting[i] {
			changes[i].hold("the proposed programs depend on one another")
			return
		}
		visiting[i] = true
		for _, h := range changes[i].helpers {
			for _, k := range byPath[hostsurface.Key(h.Resolved)] {
				related[i] = append(related[i], k)
				related[k] = append(related[k], i)
				if changes[k].Operation == "delete" {
					changes[k].hold("the proposed settings still name this program")
				}
				visit(k)
			}
		}
		done[i], visiting[i] = true, false
		order = append(order, i)
	}
	for i := range changes {
		visit(i)
	}
	var holdGroup func(int, string)
	seen := make([]bool, len(changes))
	holdGroup = func(i int, problem string) {
		if seen[i] {
			return
		}
		seen[i] = true
		if changes[i].Applicable() {
			changes[i].hold("waiting for a related change to " + problem)
		}
		changes[i].held = true
		for _, k := range related[i] {
			holdGroup(k, problem)
		}
	}
	for i, c := range changes {
		if !c.Applicable() && len(related[i]) != 0 {
			holdGroup(i, c.Path)
		}
	}
	return slices.DeleteFunc(order, func(i int) bool { return !changes[i].Applicable() })
}
func (c HostFileChange) checkHelpers(root *os.File, changes []HostFileChange) error {
	for _, want := range c.helpers {
		for _, other := range changes {
			if sameHostFile(other.Path, want.Resolved) {
				want.SHA256, want.Mode = other.CandidateSHA256, other.Mode
				break
			}
		}
		got, err := readHostHelper(root, want.Name, nil, true)
		if err != nil || got != want {
			return ErrHostFilesChanged
		}
	}
	return nil
}
