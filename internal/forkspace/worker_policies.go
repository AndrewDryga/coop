package forkspace

import (
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// Docker Desktop processes a path per case spelling. Repeating the entire
// assignment path 1,024 times can occupy the daemon for minutes. Give each
// checkout one short, stable private directory outside its mounted tree.
// The lease, not a path in a draft record, selects the assignment.
func workerPolicyPath(state *os.Root, checkout string) (string, string, error) {
	if !validCheckout(checkout) {
		return "", "", errors.New("invalid worker checkout name")
	}
	private, err := PrivateStateRoot()
	if err != nil {
		return "", "", err
	}
	scope, err := filepath.Rel(filepath.Join(private, "forks"), state.Name())
	if err != nil || !filepath.IsLocal(scope) || scope == "." {
		return "", "", errors.New("worker state is outside private storage")
	}
	info, err := state.Stat(".")
	if err != nil {
		return "", "", err
	}
	current, err := os.Lstat(state.Name())
	if err != nil || !os.SameFile(info, current) {
		return "", "", errStatePathChanged
	}
	sum := sha256.Sum256([]byte(filepath.Join(scope, checkout)))
	return private, "wp-" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:16]), nil
}

func validCheckout(s string) bool {
	rest, ok := strings.CutPrefix(s, "checkout-")
	return ok && len(rest) == 8 && strings.Trim(rest, "0123456789abcdef") == ""
}

// OpenWorkerPolicies is for frozen files only. A box must never mount
// this directory, even read-only.
func OpenWorkerPolicies(state *os.Root, checkout string) (*os.Root, error) {
	private, name, err := workerPolicyPath(state, checkout)
	if err != nil {
		return nil, err
	}
	parent, err := safefile.OpenRoot(private)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	path := filepath.Join(private, name)
	dir, err := openStateChild(parent, path, name, true)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return rootForStateFolder(dir, path)
}

// RemoveWorkerPolicies requires the checkout lease or the fork removal lock.
func RemoveWorkerPolicies(state *os.Root, checkout string) error {
	private, name, err := workerPolicyPath(state, checkout)
	if err != nil {
		return err
	}
	held, err := safefile.OpenRoot(private)
	if err != nil {
		return err
	}
	defer held.Close()
	parent, err := rootForStateFolder(held, private)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.RemoveAll(name)
}

// A fork can be removed while assignments are parked or archived. Read
// just the two levels of names in host state. Never walk a checkout.
func removeWorkerPolicies(state *os.Root, group string) error {
	base, err := state.Open(".")
	if err != nil {
		return err
	}
	defer base.Close()
	d, err := safefile.OpenDir(base, group)
	if err != nil {
		return err
	}
	defer d.Close()
	assignments, err := d.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range assignments {
		if !entry.IsDir() || len(entry.Name()) != 32 || strings.Trim(entry.Name(), "0123456789abcdef") != "" {
			continue
		}
		dir, err := safefile.OpenDir(d, entry.Name())
		if err != nil {
			return err
		}
		children, err := dir.ReadDir(-1)
		if err != nil {
			dir.Close()
			return err
		}
		root, err := rootForStateFolder(dir, filepath.Join(state.Name(), group, entry.Name()))
		dir.Close()
		if err != nil {
			return err
		}
		for _, child := range children {
			if child.IsDir() && validCheckout(child.Name()) {
				if err := RemoveWorkerPolicies(root, child.Name()); err != nil {
					root.Close()
					return fmt.Errorf("remove worker policies: %w", err)
				}
			}
		}
		root.Close()
	}
	return nil
}
