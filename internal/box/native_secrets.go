package box

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/randid"
)

// nativeRunSecret is one approved box.secrets entry for this run: the box holds decoy under name,
// and the run's broker alone holds value.
type nativeRunSecret struct {
	name, decoy, value string
	lines              []egress.RequestLine
}

// missingSecret is an optional box.secrets entry not saved on this machine: the box starts without
// its variable, and the launch and the agent's instructions name it.
type missingSecret struct {
	name  string
	hosts []string
	lines []egress.RequestLine // checked as an attached secret's are, so the file is valid on every machine
}

// attachProjectSecrets returns the run's broker with the project's approved secrets added, starting
// one for a run that has no agent account (coop run, coop shell), and the optional secrets it goes
// without. A run that reaches nothing (offline), a sign-in, or a box that runs no project work uses
// none. Anything else is refused rather than started without an approved required secret: the app
// would fail later, and less clearly. A secret the file names beyond the approval waits for approval
// and the run starts without it.
func attachProjectSecrets(cfg *config.Config, spec RunSpec, p *project.Project, policyRepo string) (*nativeRun, []missingSecret, error) {
	if spec.Login || spec.FormatCorrection || spec.HandshakeOnly || cfg.Egress == "none" {
		return spec.native, nil, nil
	}
	if spec.CapturedEgress != nil && spec.CapturedEgress.Pending != nil {
		return spec.native, nil, nil // a box that only holds an editor session while approval waits runs no project work
	}
	if spec.CapturedEgress.reachesNothing() {
		return spec.native, nil, nil // a box admitted to reach nothing reaches no secret's host either
	}
	var attached []nativeRunSecret
	var missing []missingSecret
	var err error
	switch {
	case spec.ControllerJob:
		// A remote session's secrets are its controller's: the repository's box.secrets and this
		// worker's store and approvals decide nothing for it.
		attached, err = controllerRunSecrets()
	case len(p.Box.Secrets) != 0:
		attached, missing, err = approvedRunSecrets(cfg, spec, p.Box.Secrets, policyRepo)
	}
	if err == nil && len(attached)+len(missing) != 0 {
		checked := slices.Clone(attached)
		for _, secret := range missing {
			checked = append(checked, nativeRunSecret{name: secret.name, lines: secret.lines})
		}
		err = checkRunSecrets(cfg, spec, checked)
	}
	if err != nil {
		return spec.native, nil, err
	}
	if len(attached) == 0 {
		return spec.native, missing, nil
	}
	pins := secretPins(attached, cfg.Egress == "open" && slices.Contains(spec.servePorts, 443))
	for _, args := range [][]string{cfg.ExtraRunArgs, spec.ExtraArgs} {
		if name, ok := extraHostFor(args, func(host string) bool { return slices.Contains(pins, strings.ToLower(host)) }); ok {
			return spec.native, nil, fmt.Errorf("--add-host %s would send a secret's host past co:op's broker; remove it from the runtime arguments", name)
		}
	}
	run := spec.native
	if run == nil {
		run = &nativeRun{cfg: cfg.NativeAuthorityConfig(), runID: randid.Hex(16), filtered: cfg.Egress == "filtered"}
	}
	run.secrets, run.pins = attached, pins
	// A remote job's use is its controller's to count; folding it into this machine's usage would
	// show it under the worker owner's own secret of the same name.
	run.countUsage = !spec.ControllerJob
	return run, missing, nil
}

// checkRunSecrets refuses what no source of secrets may do: carry a value in through -e, take a
// name an agent's sign-in sets in the box, or name a host its sign-in broker owns.
func checkRunSecrets(cfg *config.Config, spec RunSpec, secrets []nativeRunSecret) error {
	provider := spec.native.accountOrigins()
	for _, secret := range secrets {
		name := secret.name
		if extraEnvAssigns(cfg.ExtraRunArgs, name) || extraEnvAssigns(spec.ExtraArgs, name) {
			return fmt.Errorf("%s is a secret co:op keeps outside the box, so it cannot enter through -e", name)
		}
		for _, account := range spec.native.accountsOrNone() {
			if _, ok := account.seed.Env[name]; ok || slices.Contains(account.agent.CredentialEnvKeys(), name) {
				return fmt.Errorf("the secret %s has the name %s's sign-in sets in the box; give the secret another name", name, account.agent.DisplayName())
			}
		}
		for _, line := range secret.lines {
			for _, host := range provider {
				if egress.MatchesDomain(line.Host, host) {
					return fmt.Errorf("the secret %s names %s, which belongs to the agent's provider; co:op's sign-in broker already handles it", name, host)
				}
			}
			for _, account := range spec.native.accountsOrNone() {
				for _, host := range account.agent.NativeCredentials().Broker.RefusedHosts {
					if egress.MatchesDomain(line.Host, host) {
						return fmt.Errorf("the secret %s names %s, a host co:op never lets %s reach", name, host, account.agent.DisplayName())
					}
				}
			}
		}
	}
	return nil
}

// secretPins are the exact secret hosts the box's /etc/hosts sends to the broker, so a client that
// ignores HTTPS_PROXY reaches it too. A wildcard cannot be written in a hosts file, and an open box
// that serves port 443 itself keeps that port, so it gets none.
func secretPins(secrets []nativeRunSecret, servesTLSPort bool) []string {
	if servesTLSPort {
		return nil
	}
	var pins []string
	for _, secret := range secrets {
		for _, line := range secret.lines {
			if !strings.HasPrefix(line.Host, "*.") {
				pins = appendNew(pins, line.Host)
			}
		}
	}
	slices.Sort(pins)
	return pins
}

// pinArgs are the --add-host options that pin the run's secret hosts to the broker. They go on the
// container that owns the box's network namespace: a box sharing it shares its /etc/hosts.
func (r *nativeRun) pinArgs() []string {
	if r == nil {
		return nil
	}
	var args []string
	for _, host := range r.pins {
		args = append(args, "--add-host", host+":127.0.0.1")
	}
	return args
}

func approvedRunSecrets(cfg *config.Config, spec RunSpec, secrets project.Secrets, policyRepo string) ([]nativeRunSecret, []missingSecret, error) {
	canonical, err := canonicalProjectDir(policyRepo)
	if err != nil {
		return nil, nil, err
	}
	// The secrets used are exactly the approved ones. Admission compared the file already; reading the
	// approval again here keeps an edit made since then from riding along. A file that names more
	// secrets than were approved runs with the approved ones while the rest wait for approval.
	exposed, err := networkExposureRoots(cfg, spec)
	if err != nil {
		return nil, nil, err
	}
	root, err := NetworkStatePath()
	if err != nil {
		return nil, nil, err
	}
	approval, err := priorApproval(root, canonical, exposed)
	if err != nil {
		return nil, nil, err
	}
	if _, err := networkstate.CanonicalSecrets(secrets.Requests()); err != nil {
		return nil, nil, err
	}
	// Either the file still holds every approved secret (it may ask for more, which waits), or it
	// dropped some and asks for nothing new.
	kept := approval.KeepsSecrets(secrets)
	if approval == nil || !kept && !approval.CoversSecrets(secrets) {
		return nil, nil, fmt.Errorf("%s cannot start because box.secrets in %s is not what was approved\n\n  Review it: %s",
			networkLaunchName(spec), project.File, ApproveCommand(approvingProject(cfg), canonical))
	}
	requested, optional := approval.Secrets, approval.OptionalSecrets
	if !kept {
		// A dropped secret is never given to the box, though the approval still holds it.
		requested = maps.Clone(requested)
		maps.DeleteFunc(requested, func(name string, _ []string) bool { _, listed := secrets[name]; return !listed })
	}
	// The store sits in Coop's config root, which protectRunPrivateState fences from every runtime
	// mount. The mounts it allows by exact path are chosen sub-folders; none may hold the store.
	path := secretStorePath(cfg)
	for _, mount := range mountedWritables(cfg, spec) {
		if pathContains(mount.Host, path) {
			return nil, nil, fmt.Errorf("the box mounts %s, which holds co:op's secrets in %s", mount.Host, path)
		}
	}
	store, err := readSecretStore(cfg)
	if err != nil {
		return nil, nil, err
	}
	// A fork uses the value of the project it was made from.
	valueKey, err := secretProject(canonical)
	if err != nil {
		return nil, nil, err
	}
	var attached []nativeRunSecret
	var missing []missingSecret
	for _, name := range slices.Sorted(maps.Keys(requested)) {
		saved, ok := storedSecret{}, false
		// The value is the one saved for this project. Another project's value of the same name is
		// never used in its place.
		if store != nil {
			if at := store.valueOf(name, valueKey); at >= 0 {
				saved, ok = store.Secrets[name][at], true
			}
		}
		if !ok && !slices.Contains(optional, name) {
			return nil, nil, fmt.Errorf("box.secrets in %s uses %s, which is not saved for this project on this machine\n\n  Save it: coop secrets add %s %s",
				project.File, name, name, shellHosts(secretHosts(requested[name])))
		}
		var lines []egress.RequestLine
		for _, text := range requested[name] {
			line, err := egress.ParseRequestLine(text)
			if err != nil {
				return nil, nil, err
			}
			if ok && !saved.allows(line.Host) {
				return nil, nil, fmt.Errorf("box.secrets in %s uses %s on %s, but you saved %s only for %s\n\n  To allow it, save it again with every host: coop secrets add %s %s",
					project.File, name, line.Host, name, strings.Join(saved.Hosts, ", "), name, shellHosts(appendNew(saved.Hosts, line.Host)))
			}
			lines = append(lines, line)
		}
		if !ok {
			missing = append(missing, missingSecret{name: name, hosts: secretHosts(requested[name]), lines: lines})
			continue
		}
		attached = append(attached, nativeRunSecret{name: name, decoy: store.secretDecoy(canonical, name), value: saved.Value, lines: lines})
	}
	return attached, missing, nil
}

// SecretStandIn is a variable a project's box.secrets sets and the value agents see in the box. The
// value is empty while no real one is saved here, because the box then does not set the variable.
type SecretStandIn struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// SecretStandIns is the stand-in of every secret the project at repo lists.
func SecretStandIns(cfg *config.Config, repo string) ([]SecretStandIn, error) {
	review, err := ReviewSecrets(cfg, repo)
	if err != nil || len(review.Secrets) == 0 {
		return nil, err
	}
	canonical, err := canonicalProjectDir(repo)
	if err != nil {
		return nil, err
	}
	store, err := readSecretStore(cfg)
	if err != nil {
		return nil, err
	}
	var out []SecretStandIn
	for _, entry := range review.Secrets {
		one := SecretStandIn{Name: entry.Name}
		if entry.Saved && store != nil {
			one.Value = store.secretDecoy(canonical, entry.Name)
		}
		out = append(out, one)
	}
	return out, nil
}

// missingSecretsNote is the section the agent's instructions get when optional secrets are not saved
// on this machine, so it reports the missing key instead of debugging the app's failure.
func missingSecretsNote(missing []missingSecret) string {
	if len(missing) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n# Missing secrets (coop box.secrets)\n")
	b.WriteString("These optional secrets are not saved on this machine, so their variables are not set in this box:\n")
	for _, secret := range missing {
		b.WriteString("- " + secret.name + "\n")
	}
	b.WriteString("A feature that needs one fails here. Say which secret it needs and that the human can save it\n")
	b.WriteString("on the host with \"coop secrets add NAME HOST\"; nothing in here can provide it.\n")
	return b.String()
}

func (r *nativeRun) accountsOrNone() []*nativeRunAccount {
	if r == nil {
		return nil
	}
	return r.accounts
}

func secretHosts(lines []string) []string {
	var hosts []string
	for _, text := range lines {
		if line, err := egress.ParseRequestLine(text); err == nil {
			hosts = appendNew(hosts, line.Host)
		}
	}
	return hosts
}

// shellHosts joins hosts for a command a person pastes: a wildcard is quoted, since zsh would expand it.
func shellHosts(hosts []string) string {
	quoted := make([]string, len(hosts))
	for i, host := range hosts {
		quoted[i] = host
		if strings.HasPrefix(host, "*.") {
			quoted[i] = "'" + host + "'"
		}
	}
	return strings.Join(quoted, " ")
}

func appendNew(list []string, value string) []string {
	if slices.Contains(list, value) {
		return list
	}
	return append(slices.Clone(list), value)
}

// secretOrigins is every host pattern the run's secret lines name, sorted: the names the broker
// terminates TLS for, and in a filtered run the only extra names its leases may reach.
func (r *nativeRun) secretOrigins() []string {
	if r == nil {
		return nil
	}
	var hosts []string
	for _, secret := range r.secrets {
		for _, line := range secret.lines {
			hosts = appendNew(hosts, line.Host)
		}
	}
	slices.Sort(hosts)
	return hosts
}

// prepareSecrets mints a certificate for each secret origin from the run CA, adds the secrets to the
// broker's plan and writes their values beside it, in the directory only the broker mounts.
func (r *nativeRun) prepareSecrets(plan *networkgateway.NativeRunConfig, mint func(host string) ([]byte, []byte, error)) error {
	if len(r.secrets) == 0 {
		return nil
	}
	plan.SecretPins = slices.Clone(r.pins)
	values := networkgateway.NativeSecretValues{Version: 1, RunID: r.runID, Values: map[string]string{}}
	for _, secret := range r.secrets {
		plan.Secrets = append(plan.Secrets, networkgateway.NativeSecretConfig{Name: secret.name, Decoy: secret.decoy, Lines: slices.Clone(secret.lines)})
		values.Values[secret.name] = secret.value
	}
	for _, host := range r.secretOrigins() {
		certificate, key, err := mint(host)
		if err != nil {
			return err
		}
		plan.SecretOrigins = append(plan.SecretOrigins, networkgateway.NativeSecretOrigin{Host: host, Certificate: certificate, Key: key})
	}
	data, err := json.Marshal(values)
	if err != nil {
		return err
	}
	defer clear(data)
	if err := config.WriteFileAtomicMode(filepath.Join(r.dir, networkgateway.NativeSecretsFile), data, 0o444); err != nil {
		return err
	}
	if !r.countUsage {
		return nil
	}
	// The broker's own writable folder, beside its read-only one and inside the same owner-only parent.
	dir, err := brokerUsageFolder(filepath.Dir(r.dir), "usage")
	if err != nil {
		return err
	}
	names := make(map[string]string, len(r.secrets))
	for _, secret := range r.secrets {
		names[secret.name] = secret.name
	}
	r.usage = &brokerUsage{file: secretUsageFile, runID: r.runID, dir: dir, names: names}
	return nil
}

// usageMount mounts the broker's usage folder, writable, into the container that runs the broker.
func (r *nativeRun) usageMount() []string {
	if r == nil || r.usage == nil {
		return nil
	}
	return []string{"--mount", networkMount("bind", r.usage.dir, networkgateway.NativeUsageDirectory, false)}
}

// removeSecrets deletes the values once the run is over; the broker that read them has stopped.
func (r *nativeRun) removeSecrets() error {
	if r == nil || r.dir == "" || len(r.secrets) == 0 {
		return nil
	}
	if err := os.Remove(filepath.Join(r.dir, networkgateway.NativeSecretsFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// accountOrigins are the hosts whose CONNECT the run's sign-in brokers answer. A download upstream is
// not one: a box reaches a download through a rewritten local URL, so a secret may share its host.
func (r *nativeRun) accountOrigins() []string {
	if r == nil {
		return nil
	}
	var hosts []string
	for _, account := range r.accounts {
		for _, route := range account.routes {
			if !r.filtered && publicDownloadOrigin(account.routes, route.Host) {
				continue
			}
			hosts = appendNew(hosts, route.Host)
		}
	}
	slices.Sort(hosts)
	return hosts
}

// gitSmartPaths are the request paths git's smart HTTP protocol adds to a repository's URL.
var gitSmartPaths = []string{"/info/refs", "/git-upload-pack", "/git-receive-pack"}

// gitHubCredential is the secret whose decoy the box's git sends to github.com, and the notes the
// launch shows. A secret owns git there when one of its lines on exactly github.com ends in a smart
// HTTP path; with two owners git gets no credential rather than a guess. A repository that rewrites
// sends to Coop's download route never sees the decoy, so a line for one says why.
func (r *nativeRun) gitHubCredential(rewrites map[string]string) (string, []string) {
	if r == nil {
		return "", nil
	}
	var owners, notes []string
	for _, secret := range r.secrets {
		for _, line := range secret.lines {
			if line.Host != "github.com" || !slices.ContainsFunc(gitSmartPaths, func(p string) bool { return strings.HasSuffix(line.Path, p) }) {
				continue
			}
			owners = appendNew(owners, secret.name)
			for _, repository := range slices.Sorted(maps.Keys(rewrites)) {
				repoPath, ok := strings.CutPrefix(repository, "https://github.com/")
				if !ok || !coversRepository(line, "/"+repoPath) {
					continue
				}
				notes = appendNew(notes, fmt.Sprintf("github.com/%s is fetched through co:op's download route, so %s is not used for it.", repoPath, secret.name))
			}
		}
	}
	slices.Sort(owners)
	switch len(owners) {
	case 0:
		return "", notes
	case 1:
		return owners[0], notes
	}
	names := strings.Join(owners[:len(owners)-1], ", ") + " or " + owners[len(owners)-1]
	return "", append(notes, fmt.Sprintf("Git over HTTPS to github.com could use %s, so co:op set no credential for it. Keep git lines for github.com under one secret.", names))
}

// coversRepository reports whether line covers a smart HTTP request to the repository at repoPath
// on github.com.
func coversRepository(line egress.RequestLine, repoPath string) bool {
	method := line.Method
	if method == "ANY" {
		method = "GET"
	}
	return slices.ContainsFunc(gitSmartPaths, func(p string) bool { return line.Matches(method, "github.com", repoPath+p) })
}
