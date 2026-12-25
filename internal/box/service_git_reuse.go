package box

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type gitUpKey struct{}
type gitUp struct {
	file  string
	ports []ServicePort
}

const serviceGitLabel = "coop.service-git"

// Random sources force Compose to recreate a container. For a full ordinary
// up, keep a healthy, exact stack instead. Never give Compose the previous
// writable sources. A partial match must take the normal creation path.
func (g *serviceGitStore) matchUp(parent context.Context, repo string, data []byte, names, args []string) (base string, matched bool) {
	request, ok := parent.Value(gitUpKey{}).(gitUp)
	if !ok {
		return "", false
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	config, err := resolvedServiceConfig(ctx, g.rt, args)
	if err != nil {
		return "", false
	}
	var doc struct {
		Services map[string]struct {
			Image string
			Pull  string `json:"pull_policy"`
			Build any
		}
	}
	if json.Unmarshal(config, &doc) != nil || len(doc.Services) != len(names) {
		return "", false
	}
	checkout, err := identifyServiceCheckout(repo)
	if err != nil {
		return "", false
	}
	access, err := checkout.dockerDefinition(&shadowPlans{}, repo, request.file, data, names)
	if err != nil {
		return "", false
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s %x\n", access, sha256.Sum256(config))
	for _, name := range names {
		service := doc.Services[name]
		if service.Image == "" || service.Build != nil || !slices.Contains([]string{"", "never", "missing", "if_not_present"}, service.Pull) {
			return "", false
		}
		if service.Pull != "never" && !strings.Contains(service.Image, "@") {
			leaf := filepath.Base(service.Image)
			if !strings.Contains(leaf, ":") || strings.HasSuffix(leaf, ":latest") {
				return "", false
			}
		}
		id, err := g.rt.ComposeImageID(ctx, service.Image)
		if err != nil || id == "" {
			return "", false
		}
		fmt.Fprintf(h, "%q %q\n", name, id)
	}
	base = fmt.Sprintf("%x", h.Sum(nil))
	ids, err := g.rt.ComposeProjectContainerIDs(ctx, g.project)
	if err != nil || len(ids) != len(names) {
		return base, false
	}
	expected, err := privateGitDefinition(ctx, base, repo, request.file, data, names)
	if err != nil || expected == "" {
		return base, false
	}
	file, err := filepath.Abs(request.file)
	if err != nil {
		return base, false
	}
	for _, name := range names {
		container, found, err := g.rt.ObserveServiceContainer(ctx, map[string]string{
			composeProjectLabel: g.project, composeWorkingDirLabel: filepath.Dir(file), composeServiceLabel: name, composeOneoffLabel: "False", serviceGitLabel: expected,
		})
		if err != nil || !found || !slices.Contains(ids, container.ID) {
			return base, false
		}
		ports := slices.DeleteFunc(slices.Clone(request.ports), func(port ServicePort) bool { return port.Service != name })
		// An explicit up reruns completed setup and migration jobs.
		// Session joins handle completed dependencies separately.
		if !serviceContainerUp(container) || len(eligibleObservedServicePorts(container, "", ports)) != len(ports) {
			return base, false
		}
	}
	return base, checkout.check(repo) == nil
}
