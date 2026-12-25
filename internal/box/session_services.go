package box

import (
	"bytes"
	"context"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// Keep the checkout's development stack across direct commands. Its own
// private mounts relay ordinary saves. A modified Compose file, an editor,
// or an unrelated fork must never acquire that stack.
func (s *RunSpec) sessionCompose(file string) string {
	g := s.gateCheckout
	if g == nil || g.worker == nil || g.worker.session == nil || s.Repo != g.dir ||
		(s.ActivityKind != forkspace.ExecutionInteractive && s.ActivityKind != forkspace.ExecutionForkInteractive) ||
		runServiceOwner(*s) != "" || !g.worker.session.accepts(g.parent, *s) || g.worker.session.checkWorkspace(g.parent) != nil {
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
	s.devStack = true
	s.devDefinition = data
	return host
}

// Use only for service discovery and startup. Keep the foreground box,
// its runtime binding, provider and filesystem grants on the original spec.
func (s RunSpec) serviceLaunchSpec() RunSpec {
	if s.devStack {
		s.Repo = s.PolicyRepo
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
