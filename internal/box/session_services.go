package box

import (
	"bytes"
	"context"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"go.yaml.in/yaml/v3"
)

// A local development stack without checkout mounts belongs to coop up,
// not to the command that happens to start it. Never let a draft's Compose
// edits select a host stack or bind a service to a different workspace.
func (s *RunSpec) sessionCompose(file string) string {
	g := s.gateCheckout
	if g == nil || g.worker == nil || g.worker.session == nil || s.ActivityKind != forkspace.ExecutionInteractive || s.Repo != g.dir ||
		s.ActivityRepo != g.parent || s.PolicyRepo != g.parent || runServiceOwner(*s) != "" || s.Review || s.ControllerJob {
		return file
	}
	if file == "" {
		s.devStack = true
		return file
	}
	rel, err := filepath.Rel(s.Repo, file)
	if err != nil || !filepath.IsLocal(rel) {
		return file
	}
	host := filepath.Join(g.parent, rel)
	data, err := readValidatedCompose(host, g.parent, false)
	if err != nil {
		return file
	}
	draft, err := readValidatedCompose(file, s.Repo, false)
	if err != nil || !bytes.Equal(data, draft) {
		return file
	}
	var doc composeDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return file
	}
	for _, svc := range doc.Services {
		for _, v := range svc.Volumes {
			src, _ := bindSourceTarget(v)
			if serviceVolumeIsBind(v, src) {
				return file
			}
		}
	}
	s.devStack = true
	s.devDefinition = data
	return host
}

// Use only for service discovery and startup. Keep the foreground box,
// its runtime binding, provider and filesystem grants on the original spec.
func (s RunSpec) serviceLaunchSpec() RunSpec {
	if s.devStack {
		s.Repo = s.ActivityRepo
		s.gateCheckout = nil
	}
	return s
}

func (s RunSpec) serviceDefinitionContext(ctx context.Context) context.Context {
	if s.devDefinition != nil {
		return context.WithValue(ctx, controllerComposeDefinitionKey{}, s.devDefinition)
	}
	return ctx
}

// Port discovery belongs to the visible checkout even when a service
// needs a private bind. A fork keeps its own port allocation.
func (s RunSpec) serveWorkspace() string {
	if g := s.gateCheckout; g != nil && g.worker != nil && g.worker.session != nil {
		return s.executionWorkspace()
	}
	return s.Repo
}

func (s RunSpec) stackDefinition(file string) ([]byte, error) {
	return serviceComposeDefinition(s.serviceDefinitionContext(context.Background()), file, s.Repo, s.RepoReadOnly)
}
