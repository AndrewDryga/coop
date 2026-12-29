package box

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/safefile"
	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"
)

// The wrapper token is stable across retries and contains no account text.
func codexSlot(account string) string {
	key := sha256.Sum256([]byte(account))
	return hex.EncodeToString(key[:12])
}

type nativeRunAccount struct {
	slot              string
	remote            *remoteNativeAccount
	agent             agents.Agent
	account           string
	record            *accountAuthority
	seed              agents.NativeBrokerSeed
	routes            []agents.NativeBrokerRoute
	files             []agents.SystemFile // a backend account's public settings, read-only in the box
	backend           *agents.NativeBackend
	backendKey        string // the account's own key for its server; only the host relay uses it
	revision          uint64
	canonicalRevision uint64
	canonicalAccess   string
	canonicalExpiry   time.Time
	invalid           bool
	served            *accountAuthority             // last record published as usable; published again, within 2 minutes of the last read, while the account is too busy to read
	accessOverride    string                        // explicit default host-key selection, frozen for this run
	ephemeral         *agents.NativeCredentialState // env-only authority never published as an account
}

type nativeRun struct {
	plannedID     networkstate.PlannedExecutionID
	source        *ControllerModels
	relay         *http.Server
	appleRelay    *appleListener
	appleLocal    *appleListener // this computer's own inference server, reached in memory on Apple Container
	localVolume   string         // the relay socket's volume on Docker, mounted only in the trusted hop
	cfg           *config.Config
	runID         string
	accounts      []*nativeRunAccount
	dir, publicCA string
	publicFiles   []string
	cancel        context.CancelFunc
	workers       sync.WaitGroup
	// Only a filtered controller launch carries a tools binding.
	toolsDigest, toolsRun string

	// A filtered box can never reach what a Dropped query asks for, so only it drops the query.
	filtered bool
	// secrets are the project's approved box.secrets (attachProjectSecrets), and pins the exact hosts
	// among them the box's /etc/hosts sends to the broker. usage is their broker's counts.
	secrets    []nativeRunSecret
	pins       []string
	countUsage bool // local secrets only: a controller job's use is its controller's
	usage      *brokerUsage
	// services are the project's Compose service names, which bypass the proxy: the box reaches
	// them directly by name, and the proxy only brokers credentials, so it refuses them.
	services []string
}

func planNativeRun(ctx context.Context, cfg *config.Config, rt runtime.Runtime, spec RunSpec) (*nativeRun, error) {
	return planNativeAccounts(ctx, cfg, rt, spec, true)
}

func planNativeAccounts(ctx context.Context, cfg *config.Config, rt runtime.Runtime, spec RunSpec, persistent bool) (*nativeRun, error) {
	if !spec.Homes || spec.Login || cfg.Egress == "none" {
		return nil, nil
	}
	source, err := controllerModels()
	if err != nil {
		return nil, err
	}
	if c := spec.CapturedEgress; c != nil && (c.controllerModels || source != nil) {
		if !c.controllerModels || !spec.ControllerJob || source == nil || source.Session != c.SessionID || source.JobDigest != c.JobDigest || cfg.Egress != "filtered" {
			return nil, errors.New("controller model source does not match the filtered capture")
		}
	}
	if source != nil {
		if len(runAccounts(cfg, spec, agents.ServerProvider)) > 1 {
			return nil, errors.New("remote controller jobs require one Codex account")
		}
		return planRemoteNativeAccounts(ctx, cfg, spec, persistent, source)
	}
	run := &nativeRun{cfg: cfg.NativeAuthorityConfig(), runID: randid.Hex(16), filtered: cfg.Egress == "filtered"}
	for _, provider := range credentialScope(cfg, spec) {
		ag, _ := agents.Get(provider)
		if err := validateNativeOverrides(cfg, spec, ag); err != nil {
			return nil, err
		}
		accounts := runAccounts(cfg, spec, provider)
		if len(accounts) > networkgateway.MaxNativeAccounts {
			return nil, fmt.Errorf("a run supports up to %d Codex accounts", networkgateway.MaxNativeAccounts)
		}
		for i, account := range accounts {
			slot := ""
			if i != 0 {
				slot = codexSlot(account)
			}
			record, exists, err := ensureNativeAccount(ctx, cfg, ag, account)
			if err != nil {
				return nil, err
			}
			if exists && record.Revoked {
				return nil, removedAccountError(cfg, ag, account, fmt.Errorf("%s account %q was removed; use coop login", provider, account))
			}
			if exists {
				// A failed renewal here stops the launch, so renew only an access that would not cover the
				// deadline; renewing ahead is left to serve, which retries.
				deadline := time.Now().Add(nativeRenewalDeadline)
				record, err = renewNativeAccount(ctx, cfg, ag, account, deadline, deadline)
				if err != nil {
					// A refused grant is recorded by now, so an account that needs a sign-in says so in
					// the words coop credentials uses for it.
					if need := ProfileSignIn(cfg, provider, account, time.Now()); need != agents.SignedIn {
						return nil, &agents.SignInError{Need: need, Target: agents.LoginTarget(provider, account), Err: err}
					}
					return nil, fmt.Errorf("prepare %s account %q: %w", provider, account, err)
				}
			}
			var state agents.NativeCredentialState
			if exists {
				state, err = ag.NativeCredentials().Inspect(record.Artifacts, time.Now())
				if err != nil {
					return nil, err
				}
			}
			// Derive an environment overlay from this exact canonical epoch. A second
			// authority read could mistake a concurrent host sign-in for an env key.
			overlay, environment, err := nativeEnvironment(run.cfg, ag, account, state)
			if err != nil {
				return nil, err
			}
			if !exists && !environment {
				if len(accounts) > 1 {
					return nil, fmt.Errorf("sign in to %s account %q before running this preset", provider, account)
				}
				continue
			}
			if !exists {
				record = &accountAuthority{Epoch: 1, Revision: 1, Selection: overlay.Selection, Principal: overlay.Principal}
			}
			native := ag.NativeCredentials()
			if native.Broker.Seed == nil || native.Broker.Routes == nil {
				return nil, fmt.Errorf("%s has no native broker contract", provider)
			}
			seed, err := native.Broker.Seed(record.Selection)
			if slot != "" {
				seed, err = agents.CodexSlotSeed(record.Selection, slot)
			}
			if err != nil {
				return nil, err
			}
			if native.Broker.Env != nil {
				env, err := native.Broker.Env(record.Selection, cfg.EffortFor(provider))
				if err != nil {
					return nil, err
				}
				for key, value := range env {
					seed.Env[key] = value
				}
			}
			routes, files, err := nativeAccountRoutes(cfg, native, state, record.Selection)
			if err != nil {
				return nil, err
			}
			if slot != "" {
				if state.Backend != nil && state.Backend.Loopback {
					if _, used := run.localBackend(); used {
						return nil, errors.New("use only one loopback model server in a preset")
					}
				}
			} else if persistent {
				home, err := cfg.NativeHome(provider)
				if err != nil {
					return nil, err
				}
				if err := prepareNativeAuth(ctx, home, native, &seed); err != nil {
					return nil, fmt.Errorf("%s repository account state in %s (recovery custody: %s): %w", provider, home, filepath.Dir(home), err)
				}
			} else {
				seed.StorageHostname, seed.StorageUsername = "coop-native-"+randid.Hex(12), "node"
			}
			selected := &nativeRunAccount{slot: slot, agent: ag, account: account, record: record, seed: seed, routes: routes, files: files, backend: state.Backend}
			if state.Backend != nil && !state.Backend.Keyless {
				selected.backendKey = state.AccessToken
			}
			if !exists {
				selected.ephemeral = &overlay
			} else if environment {
				selected.accessOverride = overlay.AccessToken
			}
			run.accounts = append(run.accounts, selected)
		}
	}
	if len(run.accounts) == 0 {
		return nil, nil
	}
	return run, nil
}

func (a *nativeRunAccount) inspect(record *accountAuthority) (agents.NativeCredentialState, error) {
	if a.remote != nil {
		return agents.NativeCredentialState{Selection: a.remote.selection, AccountID: a.remote.accountID, Ready: true}, nil
	}
	if a.ephemeral != nil {
		return *a.ephemeral, nil
	}
	return a.agent.NativeCredentials().Inspect(record.Artifacts, time.Now())
}

func (a *nativeRunAccount) epoch() uint64 {
	if a.remote != nil {
		return a.remote.epoch
	}
	return a.record.Epoch
}

// A running box starts renewing its access once less than nativeRenewalLead of it is left, so it rides
// out a provider outage of about 9 minutes: it keeps the access it holds, and its last retry comes 40
// to 60 s before that access expires. 10 minutes stays well under the shortest access a provider
// issues, Google's hour, which is then renewed after 50 minutes instead of 58. A renewed access only
// has to outlast nativeRenewalDeadline, the check every adapter's Renew makes.
const (
	nativeRenewalLead     = 10 * time.Minute
	nativeRenewalDeadline = 2 * time.Minute
)

// renewalLead is how long before an access expires a running box renews it, given when the box first
// saw it: half of what the access had left then, between nativeRenewalDeadline and nativeRenewalLead.
// An access issued for little more than the lead is then renewed halfway through, not at every tick.
func renewalLead(state agents.NativeCredentialState, now time.Time) time.Duration {
	if state.ExpiresAt.IsZero() {
		return nativeRenewalLead
	}
	return min(max(state.ExpiresAt.Sub(now)/2, nativeRenewalDeadline), nativeRenewalLead)
}

// refresh reads the account's current record. With renew it also renews an access that expires within
// lead of now, which is the only step that contacts the provider.
func (r *nativeRun) refresh(ctx context.Context, account *nativeRunAccount, now time.Time, renew bool, lead time.Duration) (*accountAuthority, error) {
	if account.ephemeral != nil {
		// The run's key is the env file's at launch: a removal, or a different key in its place,
		// ends the run's access.
		_, exists, err := readActiveNativeAccount(ctx, r.cfg, account.agent, account.account)
		if err == nil && !exists {
			var current agents.NativeCredentialState
			var found bool
			current, found, err = nativeEnvironment(r.cfg, account.agent, account.account, agents.NativeCredentialState{})
			exists = !found || current.AccessToken != account.ephemeral.AccessToken
		}
		if err != nil || exists {
			return nil, errors.New("environment account authority changed; restart with the selected host account")
		}
		return account.record, nil
	}
	if !renew {
		record, _, err := readActiveNativeAccount(ctx, r.cfg, account.agent, account.account)
		return record, err
	}
	return renewNativeAccount(ctx, r.cfg, account.agent, account.account, now.Add(lead), now.Add(nativeRenewalDeadline))
}

// renewalRetryable reports a renewal that failed only for passing reasons: the provider did not answer,
// it answered with a server error or a rate limit, another process held the account until this
// attempt ran out of time, or a renewal that could wait is waiting out the failure of an exchange made
// moments ago. A retry cannot replay a spent grant, because every renewal first settles
// what the last one kept. Every error a failure joins must pass, not just one: an outage joined to a
// custody failure, a refused grant or a kept answer Coop cannot use still ends the run's access, as
// does anything unclassified, since retrying only what is known to pass keeps the rest closed.
func renewalRetryable(err error) bool {
	switch err {
	case nil:
		return false
	case agents.ErrRenewalUnavailable, errAccountAuthorityBusy, context.DeadlineExceeded, errRenewalDeferred:
		return true
	}
	switch err := err.(type) {
	case interface{ Unwrap() []error }:
		joined := err.Unwrap()
		for _, err := range joined {
			if !renewalRetryable(err) {
				return false
			}
		}
		return len(joined) > 0
	case interface{ Unwrap() error }:
		return renewalRetryable(err.Unwrap())
	}
	return false
}

// The receipt is outside the writable home. Native sign-in/out is not allowed
// to publish account-wide credentials; unexpected local grants are preserved
// and refused on reuse, never overwritten by a later launch.
func prepareNativeAuth(ctx context.Context, home string, native agents.NativeCredentialSpec, seed *agents.NativeBrokerSeed) error {
	// An account's home sits at .../native-homes/<account>/<key>/home, and `coop credentials rm`
	// deletes <account>; an ACP home is never removed that way.
	if folder := filepath.Dir(filepath.Dir(home)); filepath.Base(filepath.Dir(folder)) == "native-homes" {
		release, err := lockAccountHomes(ctx, folder, false)
		if err != nil {
			return err
		}
		defer release()
	}
	custody, err := openPrivateAccountTree(filepath.Dir(home), "auth")
	if err != nil {
		return err
	}
	defer custody.close()
	lock, err := custody.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	root, err := safefile.OpenRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	type authReceipt struct {
		Version            int
		Family             string
		Hostname, Username string
	}
	want := authReceipt{Version: 1, Family: seed.Family, Hostname: "coop-native-" + randid.Hex(12), Username: "node"}
	receipt, err := os.ReadFile(filepath.Join(custody.path, "seed.json"))
	if err == nil {
		want = authReceipt{}
		if json.Unmarshal(receipt, &want) != nil || want.Version != 1 || want.Family == "" || len(want.Hostname) != 36 || !strings.HasPrefix(want.Hostname, "coop-native-") || want.Username != "node" {
			return errors.New("invalid native auth seed receipt")
		}
		if _, err := hex.DecodeString(strings.TrimPrefix(want.Hostname, "coop-native-")); err != nil {
			return errors.New("invalid native auth storage identity")
		}
		seed.StorageHostname, seed.StorageUsername = want.Hostname, want.Username
		if native.Broker.Check == nil {
			return errors.New("native credential divergence checker unavailable")
		}
		readFiles := func() (map[string][]byte, error) {
			files := map[string][]byte{}
			for _, artifact := range append(slices.Clone(native.Artifacts), native.Broker.CheckFiles...) {
				data, err := safefile.ReadRegular(root, artifact.Name, artifact.Limit)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return nil, err
				}
				files[artifact.Name] = data
			}
			return files, nil
		}
		// A first seed cut short after its receipt left some of its own files unwritten: check a
		// seed against the home as if those were in place, since any file that is present must
		// still be the seed's own.
		checkSeed := func(files map[string][]byte, seed agents.NativeBrokerSeed) error {
			filled := maps.Clone(files)
			if _, err := withMissingSeedFiles(filled, seed.Files); err != nil {
				return err
			}
			return native.Broker.Check(filled, seed)
		}
		files, err := readFiles()
		if err != nil {
			return err
		}
		if want.Family == seed.Family {
			missing, err := withMissingSeedFiles(files, seed.Files)
			if err != nil {
				return err
			}
			if err := native.Broker.Check(files, *seed); err != nil {
				return err
			}
			for _, name := range missing {
				if err := publishMissingNativeAuth(custody, root, name, seed.Files[name]); err != nil {
					return err
				}
			}
			if len(missing) == 0 {
				return nil
			}
			files, err = readFiles()
			if err != nil {
				return err
			}
			return native.Broker.Check(files, *seed)
		}
		previous, err := native.Broker.Seed(want.Family)
		if err != nil {
			return err
		}
		previous.StorageHostname, previous.StorageUsername = want.Hostname, want.Username
		if err := checkSeed(files, previous); err != nil {
			return err
		}
		// Only add missing public selectors. Native settings and unexpected grants
		// are preserved; a host account change is not permission to replace them.
		missing, err := withMissingSeedFiles(files, seed.Files)
		if err != nil {
			return err
		}
		if err := native.Broker.Check(files, *seed); err != nil {
			return err
		}
		for _, name := range missing {
			if err := publishMissingNativeAuth(custody, root, name, seed.Files[name]); err != nil {
				return err
			}
		}
		files, err = readFiles()
		if err != nil {
			return err
		}
		if err := checkSeed(files, previous); err != nil {
			return err
		}
		if err := native.Broker.Check(files, *seed); err != nil {
			return err
		}
		want.Family = seed.Family
		data, err := json.Marshal(want)
		if err != nil {
			return err
		}
		return writeAccountPrivate(custody, "seed.json", data)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, artifact := range append(slices.Clone(native.Artifacts), native.Broker.CheckFiles...) {
		if slices.Contains(native.Broker.MergeJSON, artifact.Name) {
			continue
		}
		if _, err := safefile.ReadRegular(root, artifact.Name, artifact.Limit); !errors.Is(err, os.ErrNotExist) {
			return errors.New("unmanaged native credentials already exist; preserve this home and recover with host sign-in")
		}
	}
	names := make([]string, 0, len(seed.Files))
	for name := range seed.Files {
		names = append(names, name)
	}
	slices.Sort(names)
	prepared := map[string][]byte{}
	// Public settings may already exist even when this auth family seeds no
	// files (Claude API keys). Inspect them as well, never silently bless grants.
	for _, artifact := range native.Artifacts {
		if !slices.Contains(native.Broker.MergeJSON, artifact.Name) {
			continue
		}
		data, err := safefile.ReadRegular(root, artifact.Name, artifact.Limit)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			prepared[artifact.Name] = data
		}
	}
	for _, name := range names {
		data := seed.Files[name]
		if slices.Contains(native.Broker.MergeJSON, name) {
			prior, err := safefile.ReadRegular(root, name, 1<<20)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if len(prior) > 0 {
				var old, new map[string]any
				if json.Unmarshal(prior, &old) != nil || json.Unmarshal(data, &new) != nil || old == nil || new == nil {
					return errors.New("invalid native settings seed")
				}
				mergeNativeSeed(old, new)
				data, err = json.Marshal(old)
				if err != nil {
					return err
				}
			}
		}
		prepared[name] = data
	}
	seed.StorageHostname, seed.StorageUsername = want.Hostname, want.Username
	if native.Broker.Check == nil {
		return errors.New("native credential divergence checker unavailable")
	}
	// Inspect the merged settings before publishing anything: an unmanaged
	// credential inside a settings document must not survive a first seed.
	if err := native.Broker.Check(prepared, *seed); err != nil {
		return err
	}
	// Merged settings first, then the receipt, then the other files. A seed cut short before the
	// receipt leaves only merged settings, which a retry merges again (merging is idempotent); one
	// cut short after it is finished by the receipt path above. Files written before the receipt
	// would look planted to every later launch, which would then refuse the home.
	merged := func(name string) bool { return slices.Contains(native.Broker.MergeJSON, name) }
	for _, name := range names {
		if merged(name) {
			if err := config.WriteFileAtomicMode(filepath.Join(home, name), prepared[name], 0600); err != nil {
				return err
			}
		}
	}
	data, err := json.Marshal(want)
	if err != nil {
		return err
	}
	if err := writeAccountPrivate(custody, "seed.json", data); err != nil {
		return err
	}
	for _, name := range names {
		if !merged(name) {
			if err := config.WriteFileAtomicMode(filepath.Join(home, name), prepared[name], 0600); err != nil {
				return err
			}
		}
	}
	return nil
}

// withMissingSeedFiles adds to files the seed files it lacks and returns their names, sorted.
func withMissingSeedFiles(files, seed map[string][]byte) ([]string, error) {
	var missing []string
	for name, data := range seed {
		if _, exists := files[name]; exists {
			continue
		}
		if !accountNameValid(name) {
			return nil, errors.New("invalid native seed filename")
		}
		files[name] = data
		missing = append(missing, name)
	}
	slices.Sort(missing)
	return missing, nil
}

func publishMissingNativeAuth(custody *accountAuthorityRoot, home *os.File, name string, data []byte) (result error) {
	if !accountNameValid(name) {
		return errors.New("invalid native seed filename")
	}
	stage := "public-seed-" + randid.Hex(12)
	if err := writeAccountPrivate(custody, stage, data); err != nil {
		return err
	}
	defer func() {
		result = errors.Join(result, unix.Unlinkat(int(custody.dir().Fd()), stage, 0))
	}()
	// Linked through the home's descriptor: the box mounts the home, so its path is not trusted.
	err := unix.Linkat(int(custody.dir().Fd()), stage, int(home.Fd()), name, 0)
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	return nil
}

func (r *nativeRun) hostname() string {
	if r != nil {
		for _, account := range r.accounts {
			if account.agent.NativeCredentials().Broker.BindStorageIdentity {
				return account.seed.StorageHostname
			}
		}
	}
	return ""
}

func nativeCACommand(cmd []string, secrets bool) []string {
	script := "umask 077; cat /etc/ssl/certs/ca-certificates.crt /run/coop-native-ca.pem > /tmp/coop-native-ca.pem || exit 1; export SSL_CERT_FILE=/tmp/coop-native-ca.pem GIT_SSL_CAINFO=/tmp/coop-native-ca.pem; "
	if secrets {
		// A project secret's host can be reached by any client, so the run CA joins the system list
		// that clients reading the OS store use (Erlang, OpenSSL defaults), where the image lets the
		// box user write it, and Python's requests, which brings its own list, is pointed at both.
		script += "if [ -w /etc/ssl/certs/ca-certificates.crt ]; then cat /run/coop-native-ca.pem >> /etc/ssl/certs/ca-certificates.crt; fi; export REQUESTS_CA_BUNDLE=/tmp/coop-native-ca.pem; "
	}
	return append([]string{"sh", "-c", script + "exec \"$@\"", "coop-native"}, cmd...)
}

func mergeNativeSeed(destination, seed map[string]any) {
	for key, value := range seed {
		object, isObject := value.(map[string]any)
		existing, isExisting := destination[key].(map[string]any)
		if isObject && isExisting {
			mergeNativeSeed(existing, object)
		} else {
			destination[key] = value
		}
	}
}

func (r *nativeRun) codexMounts(base []agents.MCPMount, home string) ([]agents.MCPMount, error) {
	var clients []*nativeRunAccount
	for _, account := range r.accounts {
		if account.agent.Name() == agents.ServerProvider {
			clients = append(clients, account)
		}
	}
	if len(clients) < 2 {
		return base, nil
	}
	if len(base) != 1 || base[0].BoxPath != home+"/.codex/config.toml" {
		return nil, errors.New("missing Codex client settings")
	}
	var mounts []agents.MCPMount
	for _, client := range clients {
		dir := home + "/.codex"
		if client.slot != "" {
			dir = "/etc/codex/slots/" + client.slot
			mounts = append(mounts, agents.MCPMount{BoxPath: dir + "/auth.json", Content: string(client.seed.Files["auth.json"])})
		}
		files, err := agents.CodexSlotConfig(base[0].Content, dir, client.files, client.slot != "")
		if err != nil {
			return nil, err
		}
		mounts = append(mounts, files...)
		client.files = nil
	}
	return mounts, nil
}

func (r *nativeRun) agentArgs(artifacts compositionArtifactOps, apple bool) ([]string, error) {
	if r == nil {
		return nil, nil
	}
	// Apple accepts file binds through -v. Its --mount requires a directory.
	publicBind := func(source, target string) []string {
		if apple {
			return []string{"-v", source + ":" + target + ":ro"}
		}
		return []string{"--mount", networkMount("bind", source, target, true)}
	}
	args := publicBind(r.publicCA, networkgateway.NativePublicCA)
	noProxy := strings.Join(append([]string{"localhost", "127.0.0.1", "::1"}, r.services...), ",")
	for _, value := range []string{"HTTPS_PROXY=http://" + networkgateway.NativeProxyAddress, "HTTP_PROXY=http://" + networkgateway.NativeProxyAddress,
		"https_proxy=http://" + networkgateway.NativeProxyAddress, "http_proxy=http://" + networkgateway.NativeProxyAddress,
		"NO_PROXY=" + noProxy, "no_proxy=" + noProxy, "NODE_EXTRA_CA_CERTS=" + networkgateway.NativePublicCA,
		"SSL_CERT_FILE=" + networkgateway.NativePublicCA} {
		args = append(args, "-e", value)
	}
	if apple && len(r.pins) > 0 {
		hosts := "127.0.0.1 localhost\n::1 localhost\n"
		for _, pin := range r.pins {
			hosts += "127.0.0.1 " + pin + "\n"
		}
		path, err := artifacts.writeFile(artifacts.parent, hosts)
		if err != nil {
			return nil, err
		}
		r.publicFiles = append(r.publicFiles, path)
		args = append(args, "--kernel-arg", "sysctl.net.ipv4.ip_unprivileged_port_start=0", "-v", path+":/etc/hosts:ro")
	}
	for _, account := range r.accounts {
		if account.slot != "" {
			args = append(args, "-e", "COOP_CODEX_"+account.slot+"="+account.seed.Env["COOP_NATIVE_CODEX_FAMILY"])
			continue
		}
		if account.agent.Name() == agents.ServerProvider {
			args = append(args, "-e", "COOP_CODEX_PRIMARY="+codexSlot(account.account))
		}
		keys := make([]string, 0, len(account.seed.Env))
		for key := range account.seed.Env {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			args = append(args, "-e", key+"="+account.seed.Env[key])
		}
		for _, file := range account.files {
			path, err := artifacts.writeFile(artifacts.parent, file.Content)
			if err != nil {
				return nil, err
			}
			r.publicFiles = append(r.publicFiles, path)
			args = append(args, publicBind(path, file.Path)...)
		}
		if len(account.seed.Helper) > 0 {
			// The helper contains ONLY the provider's public selector; it cannot
			// renew or reveal a real grant, even if another process runs it.
			if bytes.ContainsAny(account.seed.Helper, "'\x00") {
				return nil, errors.New("invalid public native helper")
			}
			body := "#!/bin/sh\nprintf '%s\\n' '" + string(bytes.TrimSpace(account.seed.Helper)) + "'\n"
			helper, err := artifacts.writeFile(artifacts.parent, body)
			if err != nil {
				return nil, err
			}
			if err := artifacts.chmod(helper, 0555); err != nil {
				return nil, err
			}
			r.publicFiles = append(r.publicFiles, helper)
			target := "/run/coop-native-" + account.agent.Name()
			args = append(args, publicBind(helper, target)...)
			args = append(args, "-e", "GROK_AUTH_PROVIDER_COMMAND="+target)
		}
	}
	for _, secret := range r.secrets {
		args = append(args, "-e", secret.name+"="+secret.decoy)
	}
	return args, nil
}

// nativeAccountRoutes are one account's routes and, for an account bound to another inference
// server, the public settings its box reads. A backend's routes come from the account record alone.
func nativeAccountRoutes(cfg *config.Config, native agents.NativeCredentialSpec, state agents.NativeCredentialState, selection string) ([]agents.NativeBrokerRoute, []agents.SystemFile, error) {
	if state.Backend == nil {
		routes, err := nativeBrokerRoutes(cfg, native, selection)
		return routes, nil, err
	}
	if native.Broker.Backend == nil || state.Backend.Kind != selection {
		return nil, nil, errors.New("this account's inference server cannot be used")
	}
	plan, err := native.Broker.Backend(*state.Backend)
	return plan.Routes, plan.Files, err
}

// nativeBrokerRoutes are the requests an account's broker forwards in this run. An eval trial must
// not search the web, so it runs without the routes only a client's web search uses.
func nativeBrokerRoutes(cfg *config.Config, native agents.NativeCredentialSpec, selection string) ([]agents.NativeBrokerRoute, error) {
	routes, err := native.Broker.Routes(selection)
	if err != nil || !cfg.EvalDisableWebTools {
		return routes, err
	}
	return slices.DeleteFunc(routes, func(route agents.NativeBrokerRoute) bool { return route.WebSearch }), nil
}

func publicDownloadOrigin(routes []agents.NativeBrokerRoute, host string) bool {
	matched := false
	for _, route := range routes {
		if route.Host != host {
			continue
		}
		if !route.CredentialFree || !route.RejectCredentials {
			return false
		}
		matched = true
	}
	return matched
}

func (r *nativeRun) origins() []string {
	if r == nil {
		return nil
	}
	var hosts []string
	for _, account := range r.accounts {
		for _, route := range account.routes {
			if !r.filtered && publicDownloadOrigin(account.routes, route.Host) {
				continue
			}
			if !slices.Contains(hosts, route.Host) {
				hosts = append(hosts, route.Host)
			}
		}
	}
	for _, download := range r.downloads() {
		if !slices.Contains(hosts, download.Upstream) {
			hosts = append(hosts, download.Upstream)
		}
	}
	slices.Sort(hosts)
	return hosts
}

func (r *nativeRun) downloads() []networkgateway.CredentialBrokerRoute {
	var routes []networkgateway.CredentialBrokerRoute
	if r == nil {
		return routes
	}
	for _, account := range r.accounts {
		if account.slot != "" {
			continue
		}
		for _, download := range account.agent.CredentialBroker().Downloads {
			if download.GitRepository == "" {
				continue
			}
			route := networkgateway.CredentialBrokerRoute{Name: download.Name, Kind: networkgateway.CredentialBrokerDownload, Upstream: download.Upstream, Port: 443}
			for _, line := range download.Allow {
				route.Allow = append(route.Allow, networkgateway.BrokerRequestLine{Method: line.Method, Path: line.Path, Query: line.Query})
			}
			routes = append(routes, route)
		}
	}
	return routes
}

func (r *nativeRun) gitRewrites() map[string]string {
	out := map[string]string{}
	if r == nil {
		return out
	}
	for _, account := range r.accounts {
		if account.slot != "" {
			continue
		}
		for _, download := range account.agent.CredentialBroker().Downloads {
			if download.GitRepository != "" {
				out[download.GitRepository] = "http://" + networkgateway.NativeProxyAddress + strings.TrimPrefix(download.GitRepository, "https://"+download.Upstream)
			}
		}
	}
	return out
}

func (r *nativeRun) selected(provider string) bool {
	if r != nil {
		for _, account := range r.accounts {
			if account.agent.Name() == provider {
				return true
			}
		}
	}
	return false
}

func (r *nativeRun) prepare(ctx context.Context, parent string) error {
	if r == nil {
		return nil
	}
	// Setup may outlast a grant. Verify every binding before opening the relay
	// or publishing even the first account to the guard.
	if r.source != nil && r.filtered {
		if err := r.checkFilteredGrants(); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp(parent, "native-")
	if err != nil {
		return err
	}
	// The outer owner-only directory keeps host custody. Only the guard can
	// mount this child; its own UID must traverse it and read atomic snapshots.
	// Creation modes inherit the operator's umask; normalize only these new
	// mounts so a private mask cannot lock out the separate guard UID.
	r.dir = filepath.Join(dir, "guard")
	if err := os.Mkdir(r.dir, 0755); err != nil {
		return err
	}
	if err := os.Chmod(r.dir, 0755); err != nil {
		return err
	}
	if r.source != nil {
		if err := r.startModelRelay(ctx); err != nil {
			return err
		}
	}
	ca, key, public, err := nativeCertificateAuthority()
	if err != nil {
		return err
	}
	r.publicCA = filepath.Join(dir, "ca.pem")
	r.publicFiles = []string{r.publicCA}
	if err := config.WriteFileAtomicMode(r.publicCA, public, 0444); err != nil {
		return err
	}
	plan := networkgateway.NativeRunConfig{Version: 1, RunID: r.runID, Downloads: r.downloads()}
	var refused []string // one account declares a host, as the plan's hosts may not repeat
	for _, account := range r.accounts {
		state, err := account.inspect(account.record)
		if err != nil {
			return err
		}
		selected := networkgateway.NativeAccountConfig{Slot: account.slot, Relay: account.remote != nil, Binding: networkgateway.NativeBrokerBinding{
			RunID: r.runID, Provider: account.agent.Name(), Account: account.account, Epoch: account.epoch()}}
		for _, host := range r.origins() {
			if !r.filtered && publicDownloadOrigin(account.routes, host) {
				continue
			}
			var lines []networkgateway.NativeBrokerRequestLine
			realHeaders, publicHeaders := map[string]string{}, map[string]string{}
			for _, route := range account.routes {
				if route.Host != host {
					continue
				}
				line := networkgateway.NativeBrokerRequestLine{Method: route.Method, Path: route.Path, Query: route.Query, Segment: route.Segment, Suffix: route.Suffix,
					Header: route.Header, HeaderPrefix: route.HeaderPrefix, ClientHeader: route.Header, ClientPrefix: route.HeaderPrefix, ClientMarker: account.seed.Marker,
					RejectCredentials: route.RejectCredentials, MaxResponseBytes: route.MaxResponseBytes, SetsPointer: route.SetsPointer, UsesPointer: route.UsesPointer,
					Models: route.Models}
				if shape := route.AccountResponse; shape != nil {
					line.AccountResponse = &networkgateway.NativeBrokerAccountResponse{
						Header: shape.Header, CollectionKey: shape.CollectionKey, IDKey: shape.IDKey,
						LegacyObjectKey: shape.LegacyObjectKey, LegacyIDKey: shape.LegacyIDKey, OrderingKey: shape.OrderingKey, DefaultIDKey: shape.DefaultIDKey,
					}
				}
				if route.CredentialFree {
					line.CredentialFree = true
					line.ClientMarker = ""
				}
				for _, query := range route.Queries {
					line.Queries = append(line.Queries, networkgateway.NativeBrokerQuery{Name: query.Name, Values: query.Values, Optional: query.Optional, MaxBytes: query.MaxBytes, Dropped: query.Dropped && r.filtered})
				}
				lines = append(lines, line)
				if route.AccountHeader != "" {
					realHeaders[route.AccountHeader] = state.AccountID
					publicHeaders[route.AccountHeader] = agents.NativeBrokerAccount
				}
			}
			if len(lines) == 0 {
				continue
			}
			certificate, private, err := nativeLeafCertificate(ca, key, host)
			if err != nil {
				return err
			}
			selected.Origins = append(selected.Origins, networkgateway.NativeOriginConfig{Host: host, Certificate: certificate, Key: private, Requests: lines,
				AccountHeaders: realHeaders, ClientAccountHeaders: publicHeaders,
				Local: account.backend != nil && account.backend.Loopback && host == agents.CodexLoopbackHost})
		}
		// An open run's broker is the proxy every proxy-aware client in the box uses, so it refuses
		// the hosts the adapter never lets its client reach. A filtered run's policy keeps them out.
		for _, host := range account.agent.NativeCredentials().Broker.RefusedHosts {
			if !r.filtered && !slices.Contains(refused, host) {
				refused = append(refused, host)
				selected.Origins = append(selected.Origins, networkgateway.NativeOriginConfig{Host: host, Refused: true})
			}
		}
		plan.Accounts = append(plan.Accounts, selected)
		if account.remote != nil {
			if err := r.publishRemote(account, false); err != nil {
				return err
			}
			continue
		}
		// As at planning, a failed renewal stops the launch, so renew only what would not cover the deadline.
		current, err := r.refresh(ctx, account, time.Now(), true, nativeRenewalDeadline)
		if err != nil {
			return err
		}
		if err := r.publish(account, current, nil); err != nil {
			return err
		}
		if account.invalid {
			return errors.New("native account changed during launch; retry with the selected host account")
		}
	}
	if err := r.prepareSecrets(&plan, func(host string) ([]byte, []byte, error) { return nativeLeafCertificate(ca, key, host) }); err != nil {
		return err
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	if err := config.WriteFileAtomicMode(filepath.Join(r.dir, "config.json"), data, 0444); err != nil {
		return err
	}
	lifetime, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	if r.usage != nil {
		r.workers.Go(func() { r.usage.follow(lifetime) })
	}
	for _, account := range r.accounts {
		r.workers.Go(func() {
			if account.remote != nil {
				r.serveRemote(lifetime, account)
			} else {
				r.serve(lifetime, account)
			}
		})
	}
	return nil
}

// serve publishes the account's access for the guard every 5 s and starts renewing it once less than
// its lead is left, until the run ends or the account can no longer be served. The access planning
// read gets nativeRenewalLead; each later one gets renewalLead from when this run first saw it. When a
// renewal fails for a passing reason, the access the account holds stays in service while it is still
// valid, and the renewal is tried again after 5 s, then 10, 20 and 40 s, then every minute: an outage
// asks the provider once per attempt, not once per tick, and the runs on one account take turns
// (renewNativeAccount). The ticks in between read the account without renewing it, so a host sign-in
// or removal still ends this run's access at the next tick that reads it. A tick reads nothing while
// another process holds the account's lock; the access last served is then published again only
// within 2 minutes of the last read, since only a read would notice a sign-in or removal.
func (r *nativeRun) serve(ctx context.Context, account *nativeRunAccount) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	read := time.Now() // when the account was last read; prepare has just read it
	lead, leadRevision := nativeRenewalLead, account.record.Revision
	var delay time.Duration
	var retry <-chan time.Time // set while a failed renewal waits; it fires when the renewal may be tried again
	for {
		var renew bool
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			renew = retry == nil
		case <-retry:
			renew, retry = true, nil
		}
		now := time.Now()
		attempt, done := context.WithTimeout(ctx, 30*time.Second)
		record, err := r.refresh(attempt, account, now, renew, lead)
		done()
		if record != nil {
			read = time.Now()
		}
		switch {
		case err != nil && renewalRetryable(err):
			if renew {
				delay = min(max(2*delay, 5*time.Second), time.Minute)
				retry = time.After(delay)
			}
			if record == nil && time.Since(read) < 2*time.Minute {
				record = account.served
			}
			err = nil
		case err == nil && renew:
			delay = 0
		}
		if record != nil && record.Revision != leadRevision {
			state, _ := account.inspect(record)
			lead, leadRevision = renewalLead(state, now), record.Revision
		}
		if r.publish(account, record, err) != nil || account.invalid {
			return
		}
	}
}

func (r *nativeRun) publish(account *nativeRunAccount, record *accountAuthority, cause error) error {
	snapshot := networkgateway.NativeAccessSnapshot{Binding: networkgateway.NativeBrokerBinding{
		RunID: r.runID, Provider: account.agent.Name(), Account: account.account, Epoch: account.record.Epoch}, Revoked: true}
	account.revision++
	snapshot.Revision = account.revision
	var canonicalState agents.NativeCredentialState
	if !account.invalid && cause == nil && record != nil && !record.Revoked && record.Epoch == account.record.Epoch &&
		record.Principal == account.record.Principal && record.Selection == account.record.Selection {
		state, err := account.inspect(record)
		now := time.Now()
		// Ready includes an expired access that could still be renewed. Serve only one the provider
		// still takes: an access that expires while renewals keep failing ends the run's access here.
		usable := state.AccessToken != "" && (state.ExpiresAt.IsZero() || state.ExpiresAt.After(now))
		if err == nil && state.Ready && usable && record.Revision >= account.canonicalRevision &&
			(record.Revision != account.canonicalRevision || state.AccessToken == account.canonicalAccess && state.ExpiresAt.Equal(account.canonicalExpiry)) {
			canonicalState = state
			snapshot.Expires = now.Add(time.Minute)
			if !state.ExpiresAt.IsZero() && state.ExpiresAt.Before(snapshot.Expires) {
				snapshot.Expires = state.ExpiresAt
			}
			snapshot.Credential = state.AccessToken
			if account.backend != nil && account.backend.Loopback {
				// The host end of the relay adds this account's key. The trusted hop never needs it.
				snapshot.Credential = localInferencePlaceholder
			}
			if account.accessOverride != "" {
				snapshot.Credential = account.accessOverride
			}
			snapshot.Revoked = false
		}
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	defer clear(data)
	// The guard mounts the containing directory, so it observes rename, not a
	// stale file-bind inode. Loss of the host publisher expires the last lease.
	file := networkgateway.NativeAccountConfig{Slot: account.slot, Binding: snapshot.Binding}
	err = config.WriteFileAtomicMode(filepath.Join(r.dir, file.SnapshotFile()), data, 0444)
	if err == nil {
		account.invalid = snapshot.Revoked
		if !snapshot.Revoked {
			account.served = record
			account.canonicalRevision = record.Revision
			account.canonicalAccess = canonicalState.AccessToken
			account.canonicalExpiry = canonicalState.ExpiresAt
		}
	}
	return err
}

func (r *nativeRun) close() error {
	if r == nil {
		return nil
	}
	if r.cancel != nil {
		r.cancel()
		r.workers.Wait()
	}
	var result error
	if r.relay != nil {
		result = errors.Join(result, r.relay.Close())
	}
	if r.dir != "" {
		for _, account := range r.accounts {
			if account.remote != nil {
				result = errors.Join(result, r.publishRemote(account, true))
			} else {
				result = errors.Join(result, r.publish(account, nil, context.Canceled))
			}
		}
	}
	// The broker writes its counts within a tenth of a second of each use. An open run's helper has
	// stopped by now, so its last write is in; a filtered guard stops after this, so a use in its
	// final tenth of a second can go uncounted.
	r.usage.merge()
	return errors.Join(result, r.removeSecrets())
}

func nativeCertificateAuthority() (*x509.Certificate, *ecdsa.PrivateKey, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, nil, err
	}
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "Coop private run broker"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().AddDate(10, 0, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, nil, err
	}
	ca, err := x509.ParseCertificate(der)
	return ca, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), err
}

func nativeLeafCertificate(ca *x509.Certificate, authority *ecdsa.PrivateKey, host string) ([]byte, []byte, error) {
	if ca == nil || authority == nil || host == "" {
		return nil, nil, errors.New("invalid native certificate authority")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, authority)
	if err != nil {
		return nil, nil, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}), err
}

// composeServiceHost is a Compose service name usable as a host name; others stay out of NO_PROXY.
var composeServiceHost = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// composeServiceNames lists the service names in the Compose file at path, sorted; none when it
// cannot be read, as the services then do not start either.
func composeServiceNames(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc composeDoc
	if yaml.Unmarshal(data, &doc) != nil {
		return nil
	}
	var names []string
	for name := range doc.Services {
		if composeServiceHost.MatchString(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}
