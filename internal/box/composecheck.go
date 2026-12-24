package box

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/safefile"
)

const maxComposeFileBytes = 1 << 20

func readValidatedCompose(path, repoRoot string, repoReadOnly bool) ([]byte, error) {
	repo, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(repo, abs)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// The read never waits on a FIFO, even if the source changes after path inspection, and rooted
	// traversal refuses out-of-repository symlinks.
	data, err := safefile.ReadRegularIn(root, rel, maxComposeFileBytes)
	switch {
	case errors.Is(err, safefile.ErrNotRegular):
		return nil, errors.New("compose source must be a regular file")
	case errors.Is(err, safefile.ErrTooLarge):
		return nil, errors.New("compose source exceeds 1 MiB")
	case err != nil:
		return nil, err
	}
	if err := validateComposeData(data, abs, repo, repoReadOnly); err != nil {
		return nil, err
	}
	return data, nil
}

func validateComposeData(data []byte, path, repoRoot string, repoReadOnly bool) error {
	var doc composeDoc
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		var typeErr *yaml.TypeError
		if errors.As(err, &typeErr) {
			return rejectedComposeSettings(data, typeErr)
		}
		return fmt.Errorf("not a plain sibling-services compose file (only image/environment/ports/volumes/healthcheck-style keys are allowed): %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("compose source must contain exactly one YAML document")
	}
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return err
	}
	if err := checkComposeValues(&node, make(map[*yaml.Node]bool)); err != nil {
		return err
	}
	if err := checkServiceVariableNames(doc); err != nil {
		return err
	}
	if err := checkReservedVolumes(doc); err != nil {
		return err
	}
	composeDir := filepath.Dir(path)
	repo, err := filepath.Abs(repoRoot)
	if err != nil {
		return err
	}
	realRepo, err := resolveExisting(repoRoot)
	if err != nil {
		return err
	}
	type bind struct {
		service  string
		written  string // the source as the file spells it, which a refusal about the file names
		source   string
		writable bool
	}
	var binds []bind
	for name, svc := range doc.Services {
		if strings.TrimSpace(svc.Image) == "" {
			return fmt.Errorf("service %q: an image is required (build: is not allowed — publish a pre-built image)", name)
		}
		if err := checkComposeEnvironment(name, svc.Environment); err != nil {
			return err
		}
		if err := checkComposeScheme(name, svc.Labels); err != nil {
			return err
		}
		exposed, _ := svc.Expose.([]any)
		if _, err := serviceURLPort(name, composeLabel(svc.Labels, servicePortLabel), containerPorts(exposed)); err != nil {
			return err
		}
		for _, p := range svc.Ports {
			if err := checkPort(name, p); err != nil {
				return err
			}
		}
		for _, v := range svc.Volumes {
			if err := checkVolume(name, v, composeDir, repo, realRepo, repoReadOnly); err != nil {
				return err
			}
			if source, _ := bindSourceTarget(v); serviceVolumeIsBind(v, source) {
				abs := source
				if !filepath.IsAbs(abs) {
					abs = filepath.Join(composeDir, source)
				}
				resolved, err := resolveExisting(abs)
				if err != nil {
					return err
				}
				_, writable := serviceVolumeTargetAccess(v)
				binds = append(binds, bind{service: name, written: source, source: resolved, writable: writable})
			}
		}
	}
	// Docker reopens each bind independently on a restart. A writable ancestor sidecar could
	// replace a nested source after validation, even when that nested bind itself is read-only.
	for _, parent := range binds {
		if !parent.writable {
			continue
		}
		for _, child := range binds {
			inside, exact, err := authorityContains(parent.source, child.source)
			if errors.Is(err, errDanglingMountSource) {
				// The comparison does not say which of its two sources it could not resolve.
				dangling := child
				if _, parentErr := resolveAuthorityPath(parent.source); parentErr != nil {
					dangling = parent
				}
				return fmt.Errorf("service %q: bind mount %q follows a link whose target does not exist — create the target or remove the link", dangling.service, dangling.written)
			}
			if err != nil {
				return err
			}
			if inside && !exact {
				return fmt.Errorf("service %q: bind source %q is nested under writable service %q bind %q — use non-overlapping sources or make the ancestor read-only", child.service, child.source, parent.service, parent.source)
			}
		}
	}
	return nil
}

// RejectedComposeSettings is every setting the strict decode refused, one per line, each naming its
// service (or volume, network or the top level) and its line, so one edit can fix them all.
type RejectedComposeSettings struct{ Problems []string }

func (e *RejectedComposeSettings) Error() string { return strings.Join(e.Problems, "\n") }

// rejectedComposeSettings turns each line of a yaml.v3 strict-decode error into the setting it is
// about. The errors carry a line and a key but not where the key sits, so one walk of the file's own
// node tree says which service each belongs to. A line in a form this does not know is kept as it is.
func rejectedComposeSettings(data []byte, typeErr *yaml.TypeError) error {
	var root yaml.Node
	_ = yaml.Unmarshal(data, &root) // the strict decode already parsed these bytes
	places := indexComposeSettings(&root)
	rejected := &RejectedComposeSettings{}
	shown := map[string]bool{}
	for _, entry := range typeErr.Errors {
		problem := entry
		if place, wrong, ok := parseComposeDecodeError(entry); ok {
			if path, found := places[place]; found {
				problem = fmt.Sprintf("%s %s (line %d)", composeSettingName(path), wrong, place.line)
			}
		}
		if !shown[problem] {
			shown[problem] = true
			rejected.Problems = append(rejected.Problems, problem)
		}
	}
	return rejected
}

// parseComposeDecodeError reads the yaml.v3 decode errors a Compose file can cause: a key the
// allowlist lacks, a key given twice, and a value of the wrong shape, which names no key, only the
// value's YAML kind.
func parseComposeDecodeError(entry string) (place composePlace, wrong string, ok bool) {
	prefix, detail, found := strings.Cut(entry, ": ")
	number, numbered := strings.CutPrefix(prefix, "line ")
	line, err := strconv.Atoi(number)
	if !found || !numbered || err != nil {
		return composePlace{}, "", false
	}
	if rest, found := strings.CutPrefix(detail, "field "); found {
		if key, _, found := strings.Cut(rest, " not found in type "); found {
			return composePlace{line: line, key: key}, "is not allowed", true
		}
	}
	if rest, found := strings.CutPrefix(detail, "mapping key "); found {
		quoted, _, _ := strings.Cut(rest, " already defined at line ")
		if key, err := strconv.Unquote(quoted); err == nil {
			return composePlace{line: line, key: key}, "is set twice", true
		}
	}
	if rest, found := strings.CutPrefix(detail, "cannot unmarshal "); found {
		kind, _, _ := strings.Cut(rest, " ")
		return composePlace{line: line, kind: kind}, "has an unsupported value", true
	}
	return composePlace{}, "", false
}

// composePlace is a mapping key on a line, or with no key a value of one YAML kind (!!map, !!seq,
// !!str...) that starts on it. The kind tells apart a wrong value from the entries inside it or
// beside it on the same line.
type composePlace struct {
	line      int
	key, kind string
}

// indexComposeSettings records each mapping entry's key path by its key's line and name, and by the
// line and kind its value starts with, keeping the deepest entry there. Services, volumes and
// networks are walked first and through anchors, so a setting a service merges from an anchor is
// named by that service rather than by the anchor's own top-level key. Every node is walked once.
func indexComposeSettings(root *yaml.Node) map[composePlace][]string {
	places := map[composePlace][]string{}
	walked := map[*yaml.Node]bool{}
	var walk func(node *yaml.Node, path []string)
	walk = func(node *yaml.Node, path []string) {
		if node == nil || walked[node] {
			return
		}
		walked[node] = true
		switch node.Kind {
		case yaml.DocumentNode, yaml.SequenceNode:
			for _, child := range node.Content {
				walk(child, path)
			}
		case yaml.AliasNode:
			walk(node.Alias, path)
		case yaml.MappingNode:
			for i := 0; i+1 < len(node.Content); i += 2 {
				key, value := node.Content[i], node.Content[i+1]
				if key.Value == "<<" && key.ShortTag() == "!!merge" {
					walk(value, path) // a merged anchor's settings belong to the mapping that merges it
					continue
				}
				entry := append(slices.Clip(path), key.Value)
				walk(value, entry) // deeper entries first, so they keep a line they share
				for _, place := range []composePlace{{line: key.Line, key: key.Value}, {line: value.Line, kind: value.ShortTag()}} {
					if _, taken := places[place]; !taken {
						places[place] = entry
					}
				}
			}
		}
	}
	doc := root
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
		doc = doc.Content[0]
	}
	for i := 0; doc.Kind == yaml.MappingNode && i+1 < len(doc.Content); i += 2 {
		switch section := doc.Content[i].Value; section {
		case "services", "volumes", "networks":
			walk(doc.Content[i+1], []string{section})
		}
	}
	walk(doc, nil)
	return places
}

// composeSettingName says where a setting sits: `service "app": privileged`, `volume "data"`, or
// `top-level include`. Keys come from a file an agent may write, so an unusual one is quoted.
func composeSettingName(path []string) string {
	nouns := map[string]string{"services": "service", "volumes": "volume", "networks": "network"}
	if noun, ok := nouns[path[0]]; ok && len(path) > 1 {
		name := fmt.Sprintf("%s %q", noun, path[1])
		if len(path) == 2 {
			return name
		}
		return name + ": " + composeKey(strings.Join(path[2:], "."))
	}
	return "top-level " + composeKey(strings.Join(path, "."))
}

func composeKey(key string) string {
	unusual := func(r rune) bool {
		return r != '_' && r != '-' && r != '.' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	}
	if key == "" || strings.ContainsFunc(key, unusual) {
		return strconv.Quote(key)
	}
	return key
}

func checkComposeValues(node *yaml.Node, seen map[*yaml.Node]bool) error {
	if node == nil || seen[node] {
		return nil
	}
	seen[node] = true
	if node.Kind == yaml.ScalarNode {
		var decoded any
		if err := node.Decode(&decoded); err != nil {
			return err
		}
		// YAML binary-tagged scalars decode before Compose interpolation.
		value, _ := decoded.(string)
		for i := 0; i+1 < len(value); i++ {
			if value[i] != '$' {
				continue
			}
			next := value[i+1]
			if next == '$' {
				i++ // Compose's escape keeps container-side variables literal on the host.
				continue
			}
			if next == '{' || next == '_' || next >= 'a' && next <= 'z' || next >= 'A' && next <= 'Z' {
				return fmt.Errorf("compose value at line %d imports the host environment — use literal values or escape container variables with $$", node.Line)
			}
		}
	}
	if node.Kind == yaml.AliasNode {
		return checkComposeValues(node.Alias, seen)
	}
	start, step := 0, 1
	if node.Kind == yaml.MappingNode {
		start, step = 1, 2 // Compose substitutes values, never mapping keys.
	}
	for i := start; i < len(node.Content); i += step {
		if err := checkComposeValues(node.Content[i], seen); err != nil {
			return err
		}
	}
	return nil
}

func checkComposeEnvironment(service string, value any) error {
	switch env := value.(type) {
	case nil:
		return nil
	case map[string]any:
		for name, value := range env {
			if value == nil {
				return fmt.Errorf("service %q: environment %q imports the host value — provide an explicit value", service, name)
			}
		}
	case []any:
		for _, value := range env {
			entry, ok := value.(string)
			if !ok || !strings.Contains(entry, "=") {
				return fmt.Errorf("service %q: environment entries must be explicit NAME=value assignments", service)
			}
		}
	default:
		return fmt.Errorf("service %q: environment must be a mapping or explicit NAME=value list", service)
	}
	return nil
}

func checkComposeScheme(service string, labels any) error {
	if value, ok := labels.(map[string]any); ok {
		if raw, present := value["coop.service.scheme"]; present {
			if scheme, _ := raw.(string); scheme == "" {
				return fmt.Errorf("service %q: coop.service.scheme needs a plain URI scheme", service)
			}
		}
	}
	if label := composeSchemeLabel(labels); label != "" && !validServiceScheme(label) {
		return fmt.Errorf("service %q: coop.service.scheme needs a plain URI scheme", service)
	}
	return nil
}

// composeSchemeLabel is what a service's coop.service.scheme label says, in the map or the list form
// of labels, or "" when it says nothing (see serviceScheme).
func composeSchemeLabel(labels any) string {
	return composeLabel(labels, "coop.service.scheme")
}

// composeLabel is what one of a service's labels says, in the map or the list form of labels, or
// "" when it is absent. YAML reads an unquoted port as a number, so a number counts as its text.
func composeLabel(labels any, key string) string {
	var found string
	switch value := labels.(type) {
	case map[string]any:
		switch raw := value[key].(type) {
		case string:
			found = raw
		case int:
			found = strconv.Itoa(raw)
		}
	case []any:
		for _, raw := range value {
			entry, _ := raw.(string)
			if text, ok := strings.CutPrefix(entry, key+"="); ok {
				found = text
			}
		}
	}
	return found
}

// checkServiceVariableNames refuses two services that would share one COOP_SERVICE_<NAME>_URL.
// serviceEnvName maps every punctuation mark to "_", so "auth-db" and "auth.db" name the same
// variable, and the box would silently get one service's URL under both names.
func checkServiceVariableNames(doc composeDoc) error {
	owner := map[string]string{}
	names := make([]string, 0, len(doc.Services))
	for name := range doc.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		exposed, _ := doc.Services[name].Expose.([]any)
		if len(containerPorts(exposed)) == 0 {
			continue
		}
		variable := serviceEnvName(name)
		if other, taken := owner[variable]; taken {
			return fmt.Errorf("services %q and %q would both be announced as COOP_SERVICE_%s_URL — rename one", other, name, variable)
		}
		owner[variable] = name
	}
	return nil
}

// composeDoc / serviceSpec / volumeDecl model the SAFE subset only. Fields we don't inspect are
// `any` (shape-flexible, inert — no host reach), so a new inert compose feature just needs adding
// here; a DANGEROUS one is rejected by KnownFields for not being present at all. Do not add a
// field without checking it can't reach the host (a path, a socket, a namespace, a privilege).
type composeDoc struct {
	Version  string                 `yaml:"version"` // ignored (compose schema version)
	Name     string                 `yaml:"name"`
	Services map[string]serviceSpec `yaml:"services"`
	Volumes  map[string]volumeDecl  `yaml:"volumes"`
	Networks map[string]networkDecl `yaml:"networks"`
}

type serviceSpec struct {
	Image           string `yaml:"image"`
	Command         any    `yaml:"command"`
	Entrypoint      any    `yaml:"entrypoint"`
	Environment     any    `yaml:"environment"` // inline map or KEY=VAL list; env_file is absent → rejected
	Ports           []any  `yaml:"ports"`       // checked: loopback-only, no `$`
	Volumes         []any  `yaml:"volumes"`     // checked: named volumes, or binds within the repo
	Expose          any    `yaml:"expose"`      // container-network only, never published to the host
	DependsOn       any    `yaml:"depends_on"`
	Healthcheck     any    `yaml:"healthcheck"`
	Restart         string `yaml:"restart"`
	WorkingDir      string `yaml:"working_dir"`
	User            string `yaml:"user"`
	Labels          any    `yaml:"labels"`
	Profiles        any    `yaml:"profiles"`
	StopGracePeriod string `yaml:"stop_grace_period"`
	Tmpfs           any    `yaml:"tmpfs"` // container tmpfs (no host source)
	MemLimit        any    `yaml:"mem_limit"`
	Cpus            any    `yaml:"cpus"`
	Networks        any    `yaml:"networks"`
}

// volumeDecl is a top-level named volume: docker-managed storage (no host path). `external: true`
// reuses an existing named volume. driver/driver_opts is absent on purpose — `driver_opts: {type:
// none, o: bind, device: /host}` is a bind mount in disguise, so KnownFields rejects it.
type volumeDecl struct {
	External bool   `yaml:"external"`
	Name     string `yaml:"name"`
}

// networkDecl is a top-level project-local network. driver/external absent → a `driver: host`
// (host networking) or an external network is rejected by KnownFields.
type networkDecl struct {
	Labels any `yaml:"labels"`
}

// checkReservedVolumes refuses Coop's workspace volume in a project's file (serviceWorkspaceVolume). A
// service that named it would get the whole workspace with no secret file shadowed, and a declaration
// of it, under its key or its Docker name, would take the place of Coop's.
//
// A run's SSH agent volume (coop-ssh-…) is refused under any of those spellings too: a service that
// mounted another run's would sign in with that run's approved keys.
func checkReservedVolumes(doc composeDoc) error {
	reserved := func(name string) bool {
		return name == serviceWorkspaceVolume || strings.HasSuffix(name, "_"+serviceWorkspaceVolume)
	}
	for key, volume := range doc.Volumes {
		if strings.HasPrefix(key, taskChannelVolumePrefix) || strings.HasPrefix(volume.Name, taskChannelVolumePrefix) {
			return fmt.Errorf("volume %q: names starting with %s are co:op task channels. Rename the volume", key, taskChannelVolumePrefix)
		}
		if strings.HasPrefix(key, sshChannelVolumePrefix) || strings.HasPrefix(volume.Name, sshChannelVolumePrefix) {
			return fmt.Errorf("volume %q: names starting with %s are co:op's SSH agent sockets — rename the volume", key, sshChannelVolumePrefix)
		}
		if reserved(key) || reserved(volume.Name) {
			return fmt.Errorf("volume %q: the name %s is co:op's own — rename the volume", key, serviceWorkspaceVolume)
		}
	}
	for name, service := range doc.Services {
		for _, entry := range service.Volumes {
			if source := namedVolumeSource(entry); strings.HasPrefix(source, taskChannelVolumePrefix) {
				return fmt.Errorf("service %q cannot mount a co:op task channel %q", name, source)
			}
			if source := namedVolumeSource(entry); strings.HasPrefix(source, sshChannelVolumePrefix) {
				return fmt.Errorf("service %q: volume %q is a co:op SSH agent socket — no service may mount one", name, source)
			}
			if source := namedVolumeSource(entry); reserved(source) {
				return fmt.Errorf("service %q: volume %q is co:op's own — use a bind of the folder instead", name, source)
			}
		}
	}
	return nil
}

// checkVolume rejects a service volume that binds a host path outside the repo. A bare
// `name:/target` (or an anonymous `/target`) is a docker-managed named volume — always safe; a
// source that looks like a path is a bind and must resolve within repoRoot. Both the short string
// form and the long `{type,source,target}` form are handled.
func checkVolume(svc string, entry any, composeDir, repo, realRepo string, repoReadOnly bool) error {
	var source string
	writable := true
	switch v := entry.(type) {
	case string:
		// "source:target[:mode]" — but an anonymous volume is just "/data" (one field, no source).
		parts := strings.SplitN(v, ":", 3)
		if len(parts) < 2 {
			return nil // anonymous volume, no host source
		}
		source = parts[0]
		if len(parts) == 3 {
			var err error
			writable, err = checkedVolumeModes(svc, source, parts[2], serviceVolumeIsBind(v, source))
			if err != nil {
				return err
			}
		}
	case map[string]any:
		if t, _ := v["type"].(string); t != "" && t != "bind" {
			return nil // volume/tmpfs/npipe — no host bind source
		}
		source, _ = v["source"].(string)
		if source == "" {
			return nil
		}
		if serviceVolumeIsBind(v, source) {
			if err := checkLongBindOptions(svc, source, v); err != nil {
				return err
			}
		}
		readOnly, _ := v["read_only"].(bool)
		writable = !readOnly
	default:
		return fmt.Errorf("service %q: unrecognized volume entry %v", svc, entry)
	}
	if !serviceVolumeIsBind(entry, source) {
		return nil // a named volume token (e.g. "pgdata"), not a host bind
	}
	if err := checkBindSource(svc, source, composeDir, repo, realRepo); err != nil {
		return err
	}
	if repoReadOnly && writable {
		return fmt.Errorf("service %q: bind mount %q is writable, but this session's repository is read-only — mount it :ro (or read_only: true)", svc, source)
	}
	if repoReadOnly {
		abs := source
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(composeDir, source)
		}
		if _, err := os.Stat(abs); err != nil {
			return fmt.Errorf("service %q: read-only bind source %q must already exist: %w", svc, source, err)
		}
	}
	return nil
}

func checkedVolumeModes(svc, source, modes string, bind bool) (bool, error) {
	writable, seenAccess := true, false
	for _, mode := range strings.Split(modes, ",") {
		switch mode {
		case "ro", "rw":
			if seenAccess {
				return false, fmt.Errorf("service %q: volume %q has conflicting access modes", svc, source)
			}
			seenAccess = true
			writable = mode == "rw"
		case "consistent", "cached", "delegated":
			// Client-side consistency hints do not add host write authority.
		case "nocopy":
			if bind {
				return false, fmt.Errorf("service %q: bind mount %q cannot use nocopy", svc, source)
			}
		default:
			return false, fmt.Errorf("service %q: volume %q has unsupported mode %q — use ro or rw without host-mutating options", svc, source, mode)
		}
	}
	return writable, nil
}

func checkLongBindOptions(svc, source string, volume map[string]any) error {
	for key := range volume {
		switch key {
		case "type", "source", "target", "read_only", "bind", "consistency":
		default:
			return fmt.Errorf("service %q: bind mount %q has unsupported option %q", svc, source, key)
		}
	}
	if value, ok := volume["read_only"]; ok {
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("service %q: bind mount %q needs a boolean read_only value", svc, source)
		}
	}
	if value, ok := volume["consistency"]; ok {
		mode, ok := value.(string)
		if !ok || !slices.Contains([]string{"consistent", "cached", "delegated"}, mode) {
			return fmt.Errorf("service %q: bind mount %q has unsupported consistency", svc, source)
		}
	}
	if raw, ok := volume["bind"]; ok {
		options, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("service %q: bind mount %q has invalid bind options", svc, source)
		}
		for key, value := range options {
			if key != "create_host_path" || value != false {
				return fmt.Errorf("service %q: bind mount %q has host-mutating or unsupported bind option %q", svc, source, key)
			}
		}
	}
	return nil
}

// looksLikePath reports whether a volume source is a host bind (a path) rather than a named-volume
// token. Docker treats a source containing a path separator or starting with `.`/`~` as a bind;
// a bare token (`pgdata`) is a named volume.
func looksLikePath(source string) bool {
	return strings.ContainsAny(source, "/\\") || strings.HasPrefix(source, ".") || strings.HasPrefix(source, "~")
}

// An explicit long-form type: bind remains a host path even when its source is a bare token.
// Short-form bare tokens are named volumes instead.
func serviceVolumeIsBind(entry any, source string) bool {
	if source == "" {
		return false
	}
	if volume, ok := entry.(map[string]any); ok {
		if kind, _ := volume["type"].(string); kind != "" {
			return kind == "bind"
		}
	}
	return looksLikePath(source)
}

// checkBindSource requires a bind source to resolve strictly within repoRoot. It rejects `$`
// (the file is validated before compose interpolates, so `${HOME}/.ssh` would look in-repo here
// but escape at run time), `~` (a home-relative path), then joins a relative source onto the
// compose file's dir and resolves symlinks on the longest existing prefix — so a symlinked
// ancestor pointing outside the repo, an absolute path, or a `..`-escape all fail containment.
//
// A source in another letter case of the repo's own path, on a disk that ignores case, fails that
// containment too, yet it is in the repo: its refusal names the spelling to use instead of calling it
// outside. repo is the root as the caller spells it, which that spelling is worked out from.
func checkBindSource(svc, source, composeDir, repo, realRepo string) error {
	if strings.Contains(source, "$") {
		return fmt.Errorf("service %q: bind mount %q uses variable interpolation, which can escape the repo — not allowed", svc, source)
	}
	if strings.HasPrefix(source, "~") {
		return fmt.Errorf("service %q: bind mount %q is home-relative — only repo-relative bind mounts are allowed", svc, source)
	}
	abs := source
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(composeDir, source)
	}
	real, err := resolveExisting(abs)
	if err != nil {
		return fmt.Errorf("service %q: bind mount %q: %v", svc, source, err)
	}
	if real != realRepo && !strings.HasPrefix(real, realRepo+string(filepath.Separator)) {
		if spelling, ok := repoBindSpelling(composeDir, repo, realRepo, real); ok {
			return fmt.Errorf(bindByAnotherPath, svc, source, spelling)
		}
		return fmt.Errorf("service %q: bind mount %q resolves outside the repo (%s) — only paths within the repo may be mounted", svc, source, realRepo)
	}
	return nil
}

// checkPort rejects a published port bound to any host interface other than loopback (D2): a bare
// "5432:5432" binds 0.0.0.0 (LAN-exposed), so a host port must name 127.0.0.1 or ::1 explicitly.
// The name localhost is refused: Docker takes an IP address here, not a host name. A single-field
// "5432" also publishes a randomly allocated host port; only expose is container-network-only. `$` is rejected for the same reason as bind sources.
func checkPort(svc string, entry any) error {
	switch v := entry.(type) {
	case string:
		return checkPortSpec(svc, v)
	case int:
		return fmt.Errorf("service %q: port %d publishes to all interfaces — use expose or an explicit loopback host address", svc, v)
	case map[string]any:
		hostIP, _ := v["host_ip"].(string)
		if hostIP == "" {
			return fmt.Errorf("service %q: port publishes to all interfaces — set host_ip: 127.0.0.1 to bind loopback only", svc)
		}
		if !isLoopback(hostIP) {
			return fmt.Errorf("service %q: port host_ip %q is not loopback — only 127.0.0.1 or ::1 may be published", svc, hostIP)
		}
		return nil
	default:
		return fmt.Errorf("service %q: unrecognized port entry", svc)
	}
}

func checkPortSpec(svc, spec string) error {
	if strings.Contains(spec, "$") {
		return fmt.Errorf("service %q: port %q uses variable interpolation — not allowed", svc, spec)
	}
	spec = strings.TrimSuffix(spec, "/tcp")
	spec = strings.TrimSuffix(spec, "/udp")
	// IPv6 host_ip is bracketed: "[::1]:5432:5432". Peel the bracket, then the rest splits on ':'.
	if strings.HasPrefix(spec, "[") {
		end := strings.Index(spec, "]")
		if end < 0 {
			return fmt.Errorf("service %q: malformed port %q", svc, spec)
		}
		if !isLoopback(spec[1:end]) {
			return fmt.Errorf("service %q: port %q binds a non-loopback address — publish to 127.0.0.1/::1 only", svc, spec)
		}
		return nil
	}
	parts := strings.Split(spec, ":")
	switch len(parts) {
	case 1:
		return fmt.Errorf("service %q: port %q publishes to all interfaces — use expose or an explicit loopback host address", svc, spec)
	case 2:
		// "hostPort:containerPort" — no host_ip means docker binds 0.0.0.0 (LAN-exposed).
		return fmt.Errorf("service %q: port %q publishes to all interfaces — write \"127.0.0.1:%s\" to bind loopback only", svc, spec, spec)
	default:
		if !isLoopback(parts[0]) {
			return fmt.Errorf("service %q: port %q binds a non-loopback address %q — publish to 127.0.0.1 or ::1 only", svc, spec, parts[0])
		}
		return nil
	}
}

func isLoopback(host string) bool {
	switch host {
	case "127.0.0.1", "::1":
		return true
	}
	return false
}

// resolveExisting returns the absolute, symlink-resolved form of p. p need not exist yet (a bind
// source can be created by compose): it resolves symlinks on the longest existing ANCESTOR and
// re-appends the missing tail, so a symlinked directory in the path can't disguise an escape.
func resolveExisting(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	rest := ""
	for {
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			return filepath.Join(resolved, rest), nil
		}
		parent := filepath.Dir(abs)
		if parent == abs { // reached the root without an existing prefix
			return filepath.Join(abs, rest), nil
		}
		rest = filepath.Join(filepath.Base(abs), rest)
		abs = parent
	}
}

// composeServiceDigests is the identity of what a `service:` grant actually
// runs. An approval names a service; the repository decides what that name
// means, and an agent may write .agent/compose.yml — so the digest of the
// reviewed stanza travels with the approval and a launch recomputes it from the
// file it is about to run. Referenced external/custom volume declarations join that definition;
// editing an unrelated service or ordinary project-owned volume is not a change to this grant.
func composeServiceDigests(composeFile, repoRoot string, repoReadOnly bool, names []string) (map[string]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if composeFile == "" {
		return nil, fmt.Errorf("this project grants the Compose service(s) %v, but it has no %s", names, project.DefaultCompose)
	}
	data, err := readValidatedCompose(composeFile, repoRoot, repoReadOnly)
	if err != nil {
		return nil, err
	}
	return composeServiceDigestsData(data, names)
}

// composeServiceDigestsData checks the frozen bytes a service launch will actually hand Compose.
func composeServiceDigestsData(data []byte, names []string) (map[string]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	var doc composeDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	names, err := composeServiceClosure(doc.Services, names)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(names))
	for _, name := range names {
		service, ok := doc.Services[name]
		if !ok {
			return nil, fmt.Errorf("%s declares no service %q", project.DefaultCompose, name)
		}
		volumes := map[string]volumeDecl{}
		for _, entry := range service.Volumes {
			if source := namedVolumeSource(entry); source != "" {
				if declaration, ok := doc.Volumes[source]; ok && (declaration.External || declaration.Name != "") {
					volumes[source] = declaration
				}
			}
		}
		definition, err := json.Marshal(service)
		if len(volumes) > 0 {
			definition, err = json.Marshal(struct {
				Service serviceSpec           `json:"service"`
				Volumes map[string]volumeDecl `json:"volumes"`
			}{Service: service, Volumes: volumes})
		}
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(append([]byte("coop-compose-service-v1\x00"+name+"\x00"), definition...))
		out[name] = hex.EncodeToString(sum[:])
	}
	return out, nil
}

func namedVolumeSource(entry any) string {
	var source string
	switch value := entry.(type) {
	case string:
		parts := strings.SplitN(value, ":", 3)
		if len(parts) < 2 {
			return ""
		}
		source = parts[0]
	case map[string]any:
		kind, _ := value["type"].(string)
		if kind != "" && kind != "volume" {
			return ""
		}
		source, _ = value["source"].(string)
	}
	if source == "" || looksLikePath(source) {
		return ""
	}
	return source
}

func outsideServiceVolumes(data []byte) ([]string, error) {
	access, err := outsideServiceVolumeAccess(data)
	if err != nil {
		return nil, err
	}
	volumes := make([]string, 0, len(access))
	for _, volume := range access {
		volumes = append(volumes, volume.Name)
	}
	return volumes, nil
}

// ServiceVolumeAccess is the actual Docker volume a Compose service would attach, and whether
// any consumer can write it. External and explicitly named volumes are outside this project.
type ServiceVolumeAccess struct {
	Name      string   `json:"name"`
	Writable  bool     `json:"writable"`
	Consumers []string `json:"consumers"`
}

func outsideServiceVolumeAccess(data []byte) ([]ServiceVolumeAccess, error) {
	var doc composeDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	seen := map[string]*ServiceVolumeAccess{}
	for name, service := range doc.Services {
		for _, entry := range service.Volumes {
			source := namedVolumeSource(entry)
			declaration, ok := doc.Volumes[source]
			if source == "" || !ok || !declaration.External && declaration.Name == "" {
				continue
			}
			actual := declaration.Name
			if actual == "" {
				actual = source
			}
			volume := seen[actual]
			if volume == nil {
				volume = &ServiceVolumeAccess{Name: actual}
				seen[actual] = volume
			}
			target, writable := serviceVolumeTargetAccess(entry)
			volume.Writable = volume.Writable || writable
			volume.Consumers = append(volume.Consumers, name+" → "+target)
		}
	}
	volumes := make([]ServiceVolumeAccess, 0, len(seen))
	for _, volume := range seen {
		slices.Sort(volume.Consumers)
		volumes = append(volumes, *volume)
	}
	slices.SortFunc(volumes, func(a, b ServiceVolumeAccess) int { return strings.Compare(a.Name, b.Name) })
	return volumes, nil
}

func serviceVolumeTargetAccess(entry any) (string, bool) {
	switch v := entry.(type) {
	case string:
		parts := strings.SplitN(v, ":", 3)
		if len(parts) < 2 {
			return "", true
		}
		return parts[1], len(parts) < 3 || !slices.Contains(strings.Split(parts[2], ","), "ro")
	case map[string]any:
		target, _ := v["target"].(string)
		readOnly, _ := v["read_only"].(bool)
		return target, !readOnly
	}
	return "", true
}

func composeServiceClosure(services map[string]serviceSpec, names []string) ([]string, error) {
	return serviceClosure(services, names, false)
}

// Authorization always covers every referenced service. Only the launch
// plan can omit optional edges into profiles that were not selected.
func serviceClosure(services map[string]serviceSpec, names []string, activeOnly bool) ([]string, error) {
	profiles := map[string]bool{}
	for _, name := range names {
		list, _ := services[name].Profiles.([]any)
		for _, value := range list {
			if profile, ok := value.(string); ok {
				profiles[profile] = true
			}
		}
	}
	disabled := func(name string) bool {
		list, _ := services[name].Profiles.([]any)
		return activeOnly && len(list) > 0 && !slices.ContainsFunc(list, func(v any) bool { profile, _ := v.(string); return profiles[profile] })
	}
	selected := make(map[string]bool, len(names))
	queue := append([]string(nil), names...)
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if selected[name] {
			continue
		}
		service, ok := services[name]
		if !ok {
			return nil, fmt.Errorf("%s declares no service %q", project.DefaultCompose, name)
		}
		selected[name] = true
		switch dependencies := service.DependsOn.(type) {
		case nil:
		case []any:
			for _, value := range dependencies {
				dependency, ok := value.(string)
				if !ok {
					return nil, fmt.Errorf("service %q has an invalid depends_on entry", name)
				}
				if disabled(dependency) {
					return nil, fmt.Errorf("service %q needs disabled service %q", name, dependency)
				}
				queue = append(queue, dependency)
			}
		case map[string]any:
			for dependency, raw := range dependencies {
				if disabled(dependency) {
					edge, _ := raw.(map[string]any)
					if edge["required"] == false {
						continue
					}
					return nil, fmt.Errorf("service %q needs disabled service %q", name, dependency)
				}
				queue = append(queue, dependency)
			}
		default:
			return nil, fmt.Errorf("service %q has invalid depends_on", name)
		}
	}
	out := make([]string, 0, len(selected))
	for name := range selected {
		out = append(out, name)
	}
	slices.Sort(out)
	return out, nil
}
