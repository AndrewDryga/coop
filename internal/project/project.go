// Package project reads a repo's .agent/project.yaml — coop's per-project config, committed with the
// repo (unlike the git-ignored rest of .agent/). It carries:
//
//   - subprojects: for a monorepo, the member project dirs whose .agent/tasks queues coop aggregates
//     automatically, so you don't hand-maintain COOP_TASKS.
//   - serve.ports: container ports coop publishes so a dev server running in the box is reachable from
//     the host browser, each mapped to a stable host port. serve.command is that dev server, which
//     `coop up --serve` runs in a box, and serve.watch the globs whose changes restart it.
//   - provides: and uses: — one project using another's dev server through the names its serve
//     ports carry (uses.go).
//   - box: the committed box policy and literal environment defaults every run in this repo
//     inherits — applied below explicit user/runtime settings (box.Run overlays it).
//   - gate: the revalidation checks `coop fork merge` runs in the box, one command or named checks
//     (an explicit COOP_GATE wins).
//   - gate_sources: exact files that implement that gate and therefore require protected review.
//
// SECURITY: this file is committed and read on the HOST from a repo you may not fully trust, so it
// must never be able to LOOSEN the user's posture. The precedence (explicit env/conf > this file >
// the built-in filtered default) lets egress tighten freely, while the file's "open" is only a
// request a human grants with coop approve (networkstate's pendingApproval) — and
// no_new_privileges is deliberately NOT a key here (its default is on;
// a committed switch could only turn it off), and box.pids may only lower the
// process cap (raising or removing it takes the user's own COOP_PIDS). box.env reaches only the container, rejects Coop's
// reserved COOP_ namespace, and stays below the user's agents/env and runtime-generated values.
package project

import (
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/prose"
	"github.com/AndrewDryga/coop/internal/yamltext"
)

// File is the repo-relative path of the project config.
const File = ".agent/project.yaml"

// Bound hostile repository input before YAML allocation or decoding.
const maxProjectBytes = 1 << 20

// box.memory and box.cpus reach docker run as they are, and Docker refuses any other form only once
// the box is being created. These are the forms internal/config accepts for COOP_MEMORY and
// COOP_CPUS, which this package cannot import (internal/importdag_test.go): keep the two in step.
var (
	memorySize = regexp.MustCompile(`(?i)^(\d+(\.\d*)?|\.\d+) ?([kmgtp](i?b)?|b)?$`)
	cpuCount   = regexp.MustCompile(`^(\d+(\.\d{0,9})?|\.\d{1,9})$`)
)

// Default box-input paths when project.yaml doesn't set box.dockerfile / box.compose. Both live
// under .agent/ (coop's committed home) — the Dockerfile alongside the sidecar compose file.
const (
	DefaultDockerfile = ".agent/Dockerfile"
	DefaultCompose    = ".agent/compose.yml"
)

// The host-port window: high, unprivileged, and away from the common dev ports (3000/5173/8080) so a
// coop-assigned host port rarely clashes with a service you're already running.
const (
	hostPortBase = 20000
	hostPortSpan = 40000 // → [20000, 60000)
)

// Project is the parsed .agent/project.yaml.
type Project struct {
	Subprojects []string `yaml:"subprojects"` // monorepo member dirs (repo-relative), each its own coop project
	Serve       Serve    `yaml:"serve"`
	Box         Box      `yaml:"box"`          // committed box policy (below an explicit COOP_* setting)
	Review      Review   `yaml:"review"`       // publication-review-only services and literal environment
	Context     Context  `yaml:"context"`      // path-routed instruction/rule/KB compilation (coop context)
	Services    Services `yaml:"services"`     // what the sibling services ASK for; grants nothing by itself
	Gate        Gate     `yaml:"gate"`         // fork-merge revalidation checks (an explicit COOP_GATE wins)
	GateSources []string `yaml:"gate_sources"` // exact repo-relative files that define the gate
	// Provides is non-secret values other projects may read through uses:, literal or a template
	// over this project's serve ports. Uses is the other projects' dev servers this one needs.
	Provides map[string]string `yaml:"provides"`
	Uses     map[string]Use    `yaml:"uses"`
	// MCP is command servers this project's boxes run once a person approves them (mcp.go).
	MCP map[string]MCPServer `yaml:"mcp"`
}

// Gate is gate:, the checks coop fork merge and coop fork review --gate run in the box: one command
// (Command), or named checks (Checks) in the order the file lists them. Both are left unsplit.
type Gate struct {
	Command string
	Checks  []Check
}

// Check is one named check of a gate.
type Check struct {
	Name    string
	Command string
}

// Bounds on named checks: a check name appears in output and JSON, and the file is untrusted input.
const (
	maxChecks        = 32
	maxCheckNameSize = 64
)

// UnmarshalYAML reads gate: as one command, or as a mapping of check names to commands, keeping
// the file's order, which is the order the checks run in. A YAML mapping decoded as a node does not
// refuse a repeated key, so this does.
func (g *Gate) UnmarshalYAML(node *yaml.Node) error {
	refuse := func(line int, format string, a ...any) error {
		return &yaml.TypeError{Errors: []string{fmt.Sprintf("line %d: gate", line) + fmt.Sprintf(format, a...)}}
	}
	switch node.Kind {
	case yaml.ScalarNode:
		g.Command = node.Value
		return nil
	case yaml.MappingNode:
	default:
		return refuse(node.Line, " should be one command, or check names with their commands")
	}
	if len(node.Content) == 0 {
		return refuse(node.Line, " lists no checks; give each check a name and a command")
	}
	if len(node.Content)/2 > maxChecks {
		return refuse(node.Line, " lists more than %d checks", maxChecks)
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || !validCheckName(key.Value) {
			return refuse(key.Line, " check name %q must be 1 to %d of a-z, 0-9, '.', '_' and '-', starting with a letter or digit", key.Value, maxCheckNameSize)
		}
		if seen[key.Value] {
			return refuse(key.Line, ".%s is listed twice", key.Value)
		}
		seen[key.Value] = true
		if value.Kind != yaml.ScalarNode || value.ShortTag() == "!!null" || strings.TrimSpace(value.Value) == "" {
			return refuse(value.Line, ".%s should be the check's command", key.Value)
		}
		g.Checks = append(g.Checks, Check{Name: key.Value, Command: value.Value})
	}
	return nil
}

// validCheckName is a check name that reads as one word in output and JSON: lowercase letters,
// digits, '.', '_' and '-', starting with a letter or digit.
func validCheckName(name string) bool {
	if name == "" || len(name) > maxCheckNameSize {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '_' || r == '-'):
		default:
			return false
		}
	}
	return true
}

// Services is what the repo asks for on behalf of its sibling services. It is a REQUEST, never a
// grant: this file is committed and an agent in the box can edit it, so the human still approves
// once per machine (`coop up`, recorded outside every repo). Its whole job is to make the ask
// documented, travel with the repo, and let a file nobody asked for stand out at the prompt.
type Services struct {
	// RequireRealFiles are repo-relative paths whose real contents the services need — a generated
	// dev TLS key a local Keycloak reads, say — rather than the empty stand-in coop mounts over
	// anything that looks like a secret.
	RequireRealFiles []string `yaml:"require_real_files"`
}

// Context is the path-routed context configuration: which committed docs to compile for a given
// scope (touched paths). See internal/contextc for the compiler; canonical AGENTS.md/CLAUDE.md are
// always included regardless of routes.
type Context struct {
	Routes []Route `yaml:"routes"`
}

// Route includes its Docs whenever any of its Paths globs matches a scope path. Both are
// repo-relative (validated in Load); Paths support `*` within a segment and `**` across segments.
type Route struct {
	Paths   []string `yaml:"paths"`   // repo-relative globs (e.g. "portal/**", "**/*.ex")
	Include []string `yaml:"include"` // repo-relative docs to compile when a path matches
}

// Serve is the serving config: container ports to publish, and the dev server `coop up --serve` runs.
type Serve struct {
	Ports []int // what your dev server listens on inside the box
	// Named is Ports with what other projects see of each: its name, readiness and scheme. It is
	// filled from serve.ports; a Serve built in code with Ports only has every port unnamed.
	Named []ServePort
	// Command is the dev server, run in a box as `coop run -- <command>` would run it: split into words
	// like gate:, never through a shell. An agent can edit it, so it only ever runs inside a box.
	Command string
	// Watch is repo-relative globs (`*` within a folder, `**` across folders) whose changes restart
	// Command under `coop up --serve --watch`.
	Watch []string
}

// Bounds on serve: input. The command is shown on one line, and each watch glob is walked on the host
// while the dev server runs.
const (
	maxServeCommandBytes = 4096
	maxServeWatch        = 32
)

func (s *Serve) validate() error {
	if strings.TrimSpace(s.Command) == "" && s.Command != "" {
		return fmt.Errorf("%s: serve.command is empty; name the command that starts the dev server", File)
	}
	if strings.ContainsAny(s.Command, "\r\n\x00") {
		return fmt.Errorf("%s: serve.command must be one line; for more, run a script or bash -c '...'", File)
	}
	if len(s.Command) > maxServeCommandBytes {
		return fmt.Errorf("%s: serve.command is longer than %d bytes", File, maxServeCommandBytes)
	}
	if len(s.Watch) > 0 && s.Command == "" {
		return fmt.Errorf("%s: serve.watch needs serve.command, the dev server it restarts", File)
	}
	if len(s.Watch) > maxServeWatch {
		return fmt.Errorf("%s: serve.watch lists more than %d globs", File, maxServeWatch)
	}
	for i, glob := range s.Watch {
		clean, ok := watchGlob(glob)
		if !ok {
			return fmt.Errorf("%s: serve.watch %q must be a relative glob inside the repo, such as config/*.json or .env.local", File, glob)
		}
		s.Watch[i] = clean
	}
	return nil
}

// watchGlob is glob in slash form when it names files inside the repository: relative, no `..`
// folder, and each folder a pattern path.Match accepts.
func watchGlob(glob string) (string, bool) {
	if strings.TrimSpace(glob) != glob || glob == "" || strings.ContainsAny(glob, "\\\x00\r\n") || path.IsAbs(glob) {
		return "", false
	}
	clean := path.Clean(glob)
	if clean == "." {
		return "", false
	}
	for _, segment := range strings.Split(clean, "/") {
		if segment == ".." {
			return "", false
		}
		if _, err := path.Match(segment, ""); err != nil {
			return "", false
		}
	}
	return clean, true
}

// Box is the committed per-repo box policy. Every field is optional; an unset field keeps the
// user's own setting (env/conf) or coop's built-in default. The booleans are pointers because
// absent must stay distinguishable from false (their defaults are true).
type Box struct {
	Dockerfile string            `yaml:"dockerfile"` // box image definition, repo-relative ("" ⇒ .agent/Dockerfile)
	Compose    string            `yaml:"compose"`    // sidecar services compose file, repo-relative ("" ⇒ .agent/compose.yml)
	Env        map[string]string `yaml:"env"`        // literal box-only environment defaults

	Egress      string        `yaml:"egress"`       // "" (unset) | "open" | "filtered" | "none" — the file spells none "offline" (egress.ParseWord)
	EgressRules []egress.Rule `yaml:"egress_rules"` // requests only; host approval supplies authority
	// Secrets names, for each secret saved with `coop secrets add`, the requests it may be used for
	// ("GET https://api.github.com/repos/o/r/**"), in canonical text. The box holds a decoy under the
	// name; a request, like the rules, until `coop approve` records it.
	Secrets Secrets   `yaml:"secrets"`
	SSH     []SSHHost `yaml:"ssh"`     // hosts the box may sign in to with a key from your SSH agent; a request until coop approve
	AutoUp  *bool     `yaml:"auto_up"` // auto-start .agent/compose.yml services (default true)
	Network *bool     `yaml:"network"` // join the sibling-services network (default true)
	Memory  string    `yaml:"memory"`  // docker --memory syntax, passed through (e.g. 4g)
	CPUs    string    `yaml:"cpus"`    // docker --cpus value
	Pids    string    `yaml:"pids"`    // --pids-limit: a positive integer that only LOWERS the cap; 0/unlimited parse but never apply
	// Private is the checkout's folders each box mounts from a volume of that checkout's own, such
	// as node_modules, so the box writes Linux files there and never reads or writes the host's.
	// It needs no approval: the box only gets an empty volume in place of a folder it could
	// already read and write. Slash-separated and cleaned by Parse.
	Private []string `yaml:"private"`
}

// Review is the trusted, committed environment used only for a disposable review candidate.
// It lets a repository use a minimal CI-like dependency stack instead of copying ignored local
// development state into the scratch clone.
type Review struct {
	Compose string            `yaml:"compose"`
	Env     map[string]string `yaml:"env"`
}

// FileError is a refusal to read the project file, kept as the sentence that says what is wrong
// with it. The file's name is not in it — every one of these is about File — and the block a person
// sees is built by the CLI, which owns the terminal (internal/importdag_test.go).
type FileError struct{ Cause string }

func (e *FileError) Error() string { return "read " + File + ": " + e.Cause }

func readError(cause string) error { return &FileError{Cause: cause} }

// fileReason turns a filesystem error into the one sentence a person can act on: the bare reason
// ("Permission denied."), without the operation and path the headline already carries.
func fileReason(err error) string {
	var perr *os.PathError
	if errors.As(err, &perr) {
		err = perr.Err
	}
	msg := err.Error()
	if msg == "" {
		return "It could not be read."
	}
	msg = prose.Start(msg)
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	return msg
}

// Load reads <repo>/.agent/project.yaml. A missing file is not an error — it returns an empty Project,
// the common single-repo case. A present-but-invalid file (bad YAML, an unknown key, an out-of-range
// port, a bad box value, or a subproject path that escapes the repo) IS an error, so a typo surfaces
// instead of silently doing nothing. Subproject paths are cleaned in place.
func Load(repo string) (*Project, error) {
	data, err := readProject(repo)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return &Project{}, nil
	}
	return Parse(data)
}

// LoadReview reads only the review stack <repo>/.agent/project.yaml declares: the one part of a
// candidate's project a controller review takes from it, since the gate it runs is the
// candidate's own code too. The rest of the file is not read, so a box setting no controller job
// uses cannot fail a review; the review block itself is checked as Load checks it. A missing file
// declares no stack.
func LoadReview(repo string) (Review, error) {
	data, err := readProject(repo)
	if err != nil || data == nil {
		return Review{}, err
	}
	return ParseReview(data)
}

// ParseReview is LoadReview for one exact project.yaml byte sequence, such as a committed copy.
func ParseReview(data []byte) (Review, error) {
	var doc struct {
		Review yaml.Node `yaml:"review"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return Review{}, fmt.Errorf("%s: %w", File, err)
	}
	var review Review
	if doc.Review.Kind != 0 {
		// Node.Decode has no KnownFields, so unknown keys are refused here. Decoding the node
		// itself, not a re-rendered copy, keeps every reported line the file's own.
		if doc.Review.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(doc.Review.Content); i += 2 {
				if key := doc.Review.Content[i]; key.Value != "compose" && key.Value != "env" {
					return Review{}, fmt.Errorf("%s: %w", File, &yaml.TypeError{Errors: []string{
						fmt.Sprintf("line %d: unknown setting %q", key.Line, key.Value)}})
				}
			}
		}
		if err := doc.Review.Decode(&review); err != nil {
			return Review{}, fmt.Errorf("%s: %w", File, yamltext.Plain(err))
		}
	}
	var err error
	if review.Compose, err = projectRelPath("review.compose", review.Compose); err != nil {
		return Review{}, err
	}
	if err := validateLiteralEnv("review.env", review.Env); err != nil {
		return Review{}, err
	}
	return review, nil
}

// readProject returns the project file's bytes, nil when the repository has none.
func readProject(repo string) ([]byte, error) {
	path := filepath.Join(repo, filepath.FromSlash(File))
	agentDir := filepath.Dir(path)
	dirInfo, err := os.Lstat(agentDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, readError(fileReason(err))
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, readError("Its " + filepath.Base(agentDir) + " folder is a symbolic link. co:op reads project config without following links.")
	}
	if !dirInfo.IsDir() {
		return nil, readError("Its " + filepath.Base(agentDir) + " path is not a folder.")
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, readError(fileReason(err))
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, readError("The file is a symbolic link. co:op requires a regular project file.")
	}
	if !info.Mode().IsRegular() {
		return nil, readError("The path is not a regular file. co:op requires a regular project file.")
	}
	data, err := readProjectFile(path, dirInfo, info)
	if err != nil {
		return nil, readError(fileReason(err))
	}
	if data == nil {
		data = []byte{}
	}
	return data, nil
}

func readProjectFile(path string, parent, before os.FileInfo) ([]byte, error) {
	dir, err := os.OpenFile(filepath.Dir(path), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil || !info.IsDir() || !os.SameFile(parent, info) {
		return nil, errors.New("project config parent changed during capture")
	}
	// Open relative to the pinned directory, not a path an agent can replace
	// after the metadata checks. NONBLOCK also makes a FIFO swap fail promptly.
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(path), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) || info.Size() > maxProjectBytes {
		return nil, errors.New("project config changed or exceeds its 1 MiB limit")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxProjectBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxProjectBytes {
		return nil, errors.New("project config exceeds its 1 MiB limit")
	}
	return data, nil
}

// Parse validates one exact project.yaml byte sequence. Load owns filesystem policy; callers that
// already hold a checked file descriptor use Parse so validation cannot race a second path read.
func Parse(data []byte) (*Project, error) {
	var p Project
	var err error
	if err := removedSSHSettings(data); err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)                                             // an unknown key is a typo doing nothing — fail loudly instead
	if err := dec.Decode(&p); err != nil && !errors.Is(err, io.EOF) { // EOF = an all-comments/empty file
		return nil, fmt.Errorf("%s: %w", File, yamltext.Plain(err))
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, fmt.Errorf("%s: %w", File, err)
		}
		return nil, fmt.Errorf("%s must not contain more than one YAML document", File)
	}
	for _, check := range []func() error{p.Serve.validatePorts, p.Serve.validate, p.validateProvides, p.validateUses, p.validateMCP} {
		if err := check(); err != nil {
			return nil, err
		}
	}
	for i, sub := range p.Subprojects {
		clean := filepath.Clean(sub)
		if clean == "." || clean == ".." || filepath.IsAbs(clean) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("%s: subproject %q must be a relative path inside the repo", File, sub)
		}
		p.Subprojects[i] = clean
	}
	for i, path := range p.Services.RequireRealFiles {
		clean := filepath.Clean(path)
		if path == "" || filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("%s: services.require_real_files %q must be a relative path inside the repo", File, path)
		}
		p.Services.RequireRealFiles[i] = filepath.ToSlash(clean)
	}
	for i, path := range p.GateSources {
		clean := filepath.Clean(path)
		if path == "" || filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("%s: gate_sources[%d] %q must be an exact relative path inside the repo", File, i, path)
		}
		p.GateSources[i] = filepath.ToSlash(clean)
	}
	// The file says "offline" — the word the flag and COOP_EGRESS use too — and the rest of coop
	// keeps its internal "none". There is no alias.
	if p.Box.Egress != "" {
		mode, err := egress.ParseWord(p.Box.Egress)
		if err != nil {
			return nil, fmt.Errorf("%s: box.egress %q — use filtered, offline or open", File, p.Box.Egress)
		}
		p.Box.Egress = string(mode)
	}
	if len(p.Box.EgressRules) > 0 {
		if p.Box.Egress != "" && p.Box.Egress != "filtered" {
			return nil, fmt.Errorf("%s: box.egress_rules require filtered mode", File)
		}
		p.Box.EgressRules, err = egress.NormalizeRules(p.Box.EgressRules)
		if err != nil {
			return nil, fmt.Errorf("%s: box.egress_rules: %w", File, err)
		}
	}
	switch p.Box.Pids {
	case "", "0", "unlimited":
	default:
		if n, err := strconv.Atoi(p.Box.Pids); err != nil || n < 1 {
			return nil, fmt.Errorf("%s: box.pids %q — use a positive integer", File, p.Box.Pids)
		}
	}
	p.Box.Memory, p.Box.CPUs = strings.TrimSpace(p.Box.Memory), strings.TrimSpace(p.Box.CPUs)
	if p.Box.Memory != "" && !memorySize.MatchString(p.Box.Memory) {
		return nil, fmt.Errorf("%s: box.memory %q — use a size such as 512m or 4g", File, p.Box.Memory)
	}
	if p.Box.CPUs != "" && !cpuCount.MatchString(p.Box.CPUs) {
		return nil, fmt.Errorf("%s: box.cpus %q — use a number of CPUs such as 0.5 or 2", File, p.Box.CPUs)
	}
	if err := normalizePrivate(p.Box.Private); err != nil {
		return nil, err
	}
	if p.Box.Dockerfile, err = projectRelPath("box.dockerfile", p.Box.Dockerfile); err != nil {
		return nil, err
	}
	if p.Box.Compose, err = projectRelPath("box.compose", p.Box.Compose); err != nil {
		return nil, err
	}
	if p.Review.Compose, err = projectRelPath("review.compose", p.Review.Compose); err != nil {
		return nil, err
	}
	if err := validateLiteralEnv("box.env", p.Box.Env); err != nil {
		return nil, err
	}
	if err := normalizeSecrets(p.Box.Secrets, p.Box.Env); err != nil {
		return nil, err
	}
	if err := normalizeSSH(p.Box.SSH, data); err != nil {
		return nil, err
	}
	if err := validateLiteralEnv("review.env", p.Review.Env); err != nil {
		return nil, err
	}
	// context.routes: every include doc and match glob must be a relative path inside the repo — the
	// compiler reads committed files on the host from a possibly-untrusted repo, so a route can never
	// point outside it (a missing include is caught at compile time, when it's actually selected).
	for i := range p.Context.Routes {
		r := &p.Context.Routes[i]
		for j, inc := range r.Include {
			clean := filepath.Clean(inc)
			if inc == "" || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
				return nil, fmt.Errorf("%s: context.routes[%d].include %q must be a relative path inside the repo", File, i, inc)
			}
			r.Include[j] = clean
		}
		for _, g := range r.Paths {
			if g == "" || filepath.IsAbs(g) || g == ".." || strings.HasPrefix(g, "../") {
				return nil, fmt.Errorf("%s: context.routes[%d].paths %q must be a non-empty relative glob inside the repo", File, i, g)
			}
		}
	}
	return &p, nil
}

const (
	maxSecrets          = 16
	maxSecretLines      = 64
	maxSecretHosts      = 32
	secretsField        = "box.secrets"
	secretLineReference = "such as GET https://api.github.com/user"
)

// boxPlumbingNames are variables Coop sets in every online box to reach its broker. A secret by one
// of these names would replace the box's own connection settings with a decoy.
var boxPlumbingNames = []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "ALL_PROXY", "SSL_CERT_FILE",
	"NODE_EXTRA_CA_CERTS", "GIT_SSL_CAINFO", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE"}

// Secret is one box.secrets entry: the requests the secret's value may be used for, and whether a box
// starts without it when it is not saved on the machine. The list form is a required secret's
// requests; the mapping form names both.
type Secret struct {
	Requests []string
	Optional bool
}

// Secrets is box.secrets, keyed by the variable each secret's decoy sets in the box.
type Secrets map[string]Secret

// Requests is each secret's request lines, the part an approval limits the value to.
func (s Secrets) Requests() map[string][]string {
	if len(s) == 0 {
		return nil
	}
	out := make(map[string][]string, len(s))
	for name, secret := range s {
		out[name] = secret.Requests
	}
	return out
}

// Optional is the names of the optional secrets, sorted; nil for none.
func (s Secrets) Optional() []string {
	var names []string
	for name, secret := range s {
		if secret.Optional {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// UnmarshalYAML reads one box.secrets entry as a list of requests, or as a mapping of requests and
// optional. A custom decoder sees no KnownFields, so it refuses an unknown or repeated key itself.
func (s *Secret) UnmarshalYAML(node *yaml.Node) error {
	refuse := func(line int, format string, a ...any) error {
		return &yaml.TypeError{Errors: []string{fmt.Sprintf("line %d: %s ", line, secretsField) + fmt.Sprintf(format, a...)}}
	}
	switch node.Kind {
	case yaml.SequenceNode:
		return node.Decode(&s.Requests)
	case yaml.MappingNode:
	default:
		return refuse(node.Line, "entry should be a list of requests, or a mapping with requests and optional")
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if seen[key.Value] {
			return refuse(key.Line, "entry lists %s twice", key.Value)
		}
		seen[key.Value] = true
		switch key.Value {
		case "requests":
			if value.Kind != yaml.SequenceNode {
				return refuse(value.Line, "requests should be a list of requests")
			}
			if err := value.Decode(&s.Requests); err != nil {
				return err
			}
		case "optional":
			if value.ShortTag() != "!!bool" {
				return refuse(value.Line, "optional should be true or false")
			}
			if err := value.Decode(&s.Optional); err != nil {
				return err
			}
		default:
			return refuse(key.Line, "entry has no field %s; use requests and optional", key.Value)
		}
	}
	return nil
}

// normalizeSecrets rewrites each box.secrets line to its canonical text and refuses a block Coop
// could not enforce exactly as written.
func normalizeSecrets(secrets Secrets, env map[string]string) error {
	if len(secrets) > maxSecrets {
		return fmt.Errorf("%s: %s names more than %d secrets", File, secretsField, maxSecrets)
	}
	hosts := map[string]bool{}
	for name, secret := range secrets {
		lines := secret.Requests
		if err := CheckSecretName(name); err != nil {
			return fmt.Errorf("%s: %s key %q %w", File, secretsField, name, err)
		}
		switch {
		case len(lines) == 0:
			return fmt.Errorf("%s: %s.%s lists no requests; add at least one, %s", File, secretsField, name, secretLineReference)
		case len(lines) > maxSecretLines:
			return fmt.Errorf("%s: %s.%s lists more than %d requests", File, secretsField, name, maxSecretLines)
		}
		if _, ok := env[name]; ok {
			return fmt.Errorf("%s: %s is in both box.env and %s; remove it from box.env, since the box gets a decoy for it", File, name, secretsField)
		}
		seen := map[string]bool{}
		for i, text := range lines {
			line, err := egress.ParseRequestLine(text)
			if err != nil {
				return fmt.Errorf("%s: %s.%s line %d %q %w", File, secretsField, name, i+1, text, err)
			}
			canonical := line.String()
			if seen[canonical] {
				return fmt.Errorf("%s: %s.%s lists %q twice", File, secretsField, name, canonical)
			}
			seen[canonical] = true
			hosts[line.Host] = true
			lines[i] = canonical
		}
	}
	if len(hosts) > maxSecretHosts {
		return fmt.Errorf("%s: %s names more than %d hosts", File, secretsField, maxSecretHosts)
	}
	return nil
}

// CheckSecretName says why name cannot name a secret, as a clause that follows the name; nil when it
// can. `coop secrets add` and box.secrets refuse the same names.
func CheckSecretName(name string) error {
	switch {
	case !validEnvName(name):
		return errors.New("must be a POSIX environment name")
	case len(name) > 64:
		return errors.New("is longer than 64 characters")
	case strings.HasPrefix(name, "COOP_"):
		return errors.New("uses co:op's reserved COOP_ namespace")
	case slices.Contains(boxPlumbingNames, strings.ToUpper(name)):
		return errors.New("is a variable co:op sets in the box to reach its broker")
	}
	return nil
}

func validateLiteralEnv(field string, values map[string]string) error {
	for key, value := range values {
		switch {
		case !validEnvName(key):
			return fmt.Errorf("%s: %s key %q must be a POSIX environment name", File, field, key)
		case strings.HasPrefix(key, "COOP_"):
			return fmt.Errorf("%s: %s key %q uses co:op's reserved COOP_ namespace", File, field, key)
		case strings.ContainsAny(value, "\r\n\x00"):
			return fmt.Errorf("%s: %s value for %s must be a single literal line", File, field, key)
		}
	}
	return nil
}

func validEnvName(key string) bool {
	if key == "" || !isEnvNameStart(key[0]) {
		return false
	}
	for i := 1; i < len(key); i++ {
		if !isEnvNameStart(key[i]) && (key[i] < '0' || key[i] > '9') {
			return false
		}
	}
	return true
}

func isEnvNameStart(c byte) bool {
	return c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

// Bounds on box.private: each folder is one volume and one mount in every box of the checkout.
const (
	maxPrivateFolders     = 16
	maxPrivateFolderBytes = 1024
)

// normalizePrivate cleans each box.private folder to its slash form and refuses one Coop could not
// mount over a folder of the checkout: outside it, the checkout itself, Git's folder or anything
// in or above one, Coop's .agent folder, a name Docker's -v cannot carry, and a folder listed twice
// or inside another. Names are compared ignoring letter case, as a Mac's disk does. Whether the
// folder is a link or a file is a fact of the disk, checked at launch.
func normalizePrivate(folders []string) error {
	if len(folders) > maxPrivateFolders {
		return fmt.Errorf("%s: box.private lists more than %d folders", File, maxPrivateFolders)
	}
	for i, folder := range folders {
		clean := path.Clean(folder)
		segments := strings.Split(clean, "/")
		switch {
		case folder == "" || strings.TrimSpace(folder) != folder || len(folder) > maxPrivateFolderBytes ||
			strings.ContainsAny(folder, "\\:,\x00\r\n") || path.IsAbs(clean) || clean == "." || slices.Contains(segments, ".."):
			return fmt.Errorf("%s: box.private %q must be a folder inside the checkout, such as node_modules or .next", File, folder)
		case slices.ContainsFunc(segments, func(s string) bool { return strings.EqualFold(s, ".git") }):
			return fmt.Errorf("%s: box.private %q is Git's folder or inside it; list the folders your build writes, such as node_modules", File, folder)
		case strings.EqualFold(segments[0], ".agent"):
			return fmt.Errorf("%s: box.private %q is in .agent, which holds co:op's own files, such as the task queue the box reads", File, folder)
		}
		for _, earlier := range folders[:i] {
			a, b := strings.ToLower(earlier), strings.ToLower(clean)
			switch {
			case a == b:
				return fmt.Errorf("%s: box.private lists %q twice", File, clean)
			case strings.HasPrefix(b, a+"/"):
				return fmt.Errorf("%s: box.private lists %q inside %q; list only %q", File, clean, earlier, earlier)
			case strings.HasPrefix(a, b+"/"):
				return fmt.Errorf("%s: box.private lists %q inside %q; list only %q", File, earlier, clean, clean)
			}
		}
		folders[i] = clean
	}
	return nil
}

// projectRelPath validates an optional repo-relative box or review path: empty
// stays empty (the default applies later); otherwise it must be a relative path inside the repo,
// returned cleaned — the same tighten-only rule as subprojects, so a committed file can't point
// coop's build/compose at something outside the repo.
func projectRelPath(field, val string) (string, error) {
	if val == "" {
		return "", nil
	}
	clean := filepath.Clean(val)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s: %s %q must be a relative path inside the repo", File, field, val)
	}
	return clean, nil
}

// DockerfileRel / ComposeRel project the box-input paths off a loaded Project: the configured
// value, else the default. Callers that already hold a *Project (e.g. Build, which Loads to fail
// loudly on a bad file) use these; the package-level helpers below are for the path-check sites.
func (p *Project) DockerfileRel() string {
	if p.Box.Dockerfile != "" {
		return p.Box.Dockerfile
	}
	return DefaultDockerfile
}

func (p *Project) ComposeRel() string {
	if p.Box.Compose != "" {
		return p.Box.Compose
	}
	return DefaultCompose
}

// DockerfilePath returns the repo-relative path to the box's Dockerfile — box.dockerfile from
// project.yaml, else DefaultDockerfile. Best-effort: a project.yaml that won't load (which the
// build/run paths surface loudly on their own Load) falls back to the default here rather than
// erroring, so path-existence checks stay total.
func DockerfilePath(repo string) string {
	p, err := Load(repo)
	if err != nil {
		return DefaultDockerfile
	}
	return p.DockerfileRel()
}

// ComposePath returns the repo-relative path to the sidecar compose file — box.compose from
// project.yaml, else DefaultCompose. Best-effort, like DockerfilePath.
func ComposePath(repo string) string {
	p, err := Load(repo)
	if err != nil {
		return DefaultCompose
	}
	return p.ComposeRel()
}

// HostPort maps a repo + container port to a host port deterministically: the same project always
// publishes to the same host port (bookmarkable, and stable across box restarts), while two different
// projects almost never collide. Deterministic rather than first-come so the URL reporter and the box
// itself agree on the mapping without having to coordinate.
func HostPort(repo string, port int) int {
	return HostPortFor(repo, strconv.Itoa(port))
}

// HostPortFor maps a repo + an arbitrary key to a host port deterministically — the same key always
// publishes to the same host port, two different keys almost never collide. HostPort is the
// port-only case (key = the port); sidecars key on "<service>:<port>" so two services sharing a
// container port — or a sidecar port equal to a serve.port — still get distinct host ports.
func HostPortFor(repo, key string) int {
	return hostPortBase + int(crc32.ChecksumIEEE([]byte(repo+":"+key))%hostPortSpan)
}

// TaskDirs returns the repo-relative .agent/tasks queue(s) for repo, aggregating a monorepo's
// subprojects so no one has to hand-maintain COOP_TASKS. A single repo (no subprojects) yields just
// ".agent/tasks". A monorepo yields each subproject's queue, plus the root's own if it has one. A
// missing project.yaml falls back to ".agent/tasks"; an invalid one returns the error.
func TaskDirs(repo string) ([]string, error) {
	p, err := Load(repo)
	if err != nil {
		return nil, err
	}
	root := filepath.Join(".agent", "tasks")
	if len(p.Subprojects) == 0 {
		return []string{root}, nil
	}
	var dirs []string
	if isDir(filepath.Join(repo, root)) {
		dirs = append(dirs, root) // the root can carry its own queue alongside the members'
	}
	for _, sub := range p.Subprojects {
		dirs = append(dirs, filepath.Join(sub, ".agent", "tasks"))
	}
	return dirs, nil
}

// NearestSubproject returns the declared member that contains rel, a repo-relative path, and is the
// deepest such member: with members that nest, a path belongs to the one closest to it, never to
// both. `coop context` scopes work to it, and `coop tasks add` files into its queue.
func NearestSubproject(subprojects []string, rel string) (string, bool) {
	best, found := "", false
	for _, sub := range subprojects {
		if rel != sub && !strings.HasPrefix(rel, sub+string(filepath.Separator)) {
			continue
		}
		if !found || len(sub) > len(best) {
			best, found = sub, true
		}
	}
	return best, found
}

func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}
