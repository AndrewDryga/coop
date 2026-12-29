package agent

import (
	"strings"
	"sync/atomic"
)

// A server is an inference server a person signed in to: OpenRouter, one on this computer, or one
// they run. A target names it like an agent (openrouter:<model>, lab:<model>). The program that
// runs is Codex, on the one account that holds the server's address, key and models, so a server
// target is a Codex target on that account and everything after parsing sees only that.
const (
	// ServerProvider is the agent that runs every server's models.
	ServerProvider = "codex"
	// ServerLocal names the server on this computer.
	ServerLocal = "local"
)

// serverKinds answers what kind of server an account of ServerProvider holds: a hosted server's
// name, ServerLocal for the one on this computer, CodexSelfHosted for a person's own, or "" for an
// ordinary sign-in and for no account. The command line sets it
// from the saved accounts once it has read its settings; until then no name is a server.
var serverKinds atomic.Pointer[func(account string) string]

// SetServerAccounts tells target parsing how to read an account's server kind.
func SetServerAccounts(kind func(account string) string) { serverKinds.Store(&kind) }

func serverKind(account string) string {
	if read := serverKinds.Load(); read != nil && *read != nil && account != "" {
		return (*read)(account)
	}
	return ""
}

// HostedServer reports whether name is a hosted server coop knows the address of.
func HostedServer(name string) bool {
	_, hosted := codexHostedBackends[name]
	return hosted
}

// ReservedServerName reports a name a person's own server cannot take: an agent, a hosted server
// or one of its accounts, or the server on this computer.
func ReservedServerName(name string) bool {
	if Valid(name) || name == ServerLocal {
		return true
	}
	for hosted := range codexHostedBackends {
		if name == hosted || strings.HasPrefix(name, hosted+"-") {
			return true
		}
	}
	return false
}

// ValidServerName reports a name a server or a hosted server's account can take: lowercase letters,
// digits, ".", "_" and "-", starting with a letter or digit. It is printed in commands and names a
// folder, also on a file system that ignores case.
func ValidServerName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i, r := range name {
		letter := r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
		if !letter && (i == 0 || (r != '.' && r != '_' && r != '-')) {
			return false
		}
	}
	return true
}

// ServerKindOf is the kind a saved server reads as: its hosted name, ServerLocal for the loopback
// address, else CodexSelfHosted.
func ServerKindOf(backend NativeBackend) string {
	if backend.Kind == CodexSelfHosted && backend.Loopback {
		return ServerLocal
	}
	return backend.Kind
}

// ServerAccount is the account that holds a server: the server's own name, or for a second key of
// a hosted server, the name and the key's label.
func ServerAccount(server, label string) string {
	if label == "" {
		return server
	}
	return server + "-" + label
}

// ServerName is how a target names the server an account holds: "openrouter", "openrouter@work",
// "lab". It is "" for an account that holds none.
func ServerName(account string) string {
	kind := serverKind(account)
	switch {
	case kind == "" || !ValidServerName(account):
		return ""
	case HostedServer(kind):
		if label, ok := strings.CutPrefix(account, kind+"-"); ok && label != "" {
			return kind + "@" + label
		}
		if account != kind {
			return "" // a hosted server's account under another name is reached as an account
		}
	case (kind == ServerLocal) != (account == ServerLocal), ReservedServerName(account) && account != ServerLocal:
		return "" // the local server goes by its own name only, and no other server takes a built-in one
	}
	return account
}

// LoginTarget is what coop login takes to sign account in again: the server it holds, which signs in
// under its own name, else provider@account.
func LoginTarget(provider, account string) string {
	if provider == ServerProvider {
		if server := ServerName(account); server != "" {
			return server
		}
	}
	return provider + "@" + account
}

// IsServer reports whether name is one a target can use in the agent's place: a hosted server,
// the local one, or a signed-in server of the person's own.
func IsServer(name string) bool {
	if Valid(name) {
		return false
	}
	return HostedServer(name) || name == ServerLocal || ServerName(name) == name && name != ""
}

// serverAccounts turns the account slot of a server target into the accounts that hold it, or
// says which sign-in is missing.
func serverAccounts(server string, labels []string) ([]string, *TargetError) {
	missing := func(name string) *TargetError {
		return &TargetError{Target: DisplayTarget(name), Headline: "Not signed in to " + DisplayTarget(name),
			Cause: "Sign in: " + LoginCommand(name), Help: "login"}
	}
	if len(labels) == 0 {
		// A built-in name answers only for its own kind of server, whatever an account of that name holds.
		if ServerName(server) != server {
			return nil, missing(server)
		}
		return []string{server}, nil
	}
	if !HostedServer(server) {
		return nil, &TargetError{Target: DisplayTarget(server), Headline: DisplayTarget(server) + " has one account",
			Cause: "Remove the account after \"@\".", Help: "login"}
	}
	var out []string
	for _, label := range labels {
		account := ServerAccount(server, label)
		if ServerName(account) != server+"@"+label {
			return nil, missing(server + "@" + label)
		}
		out = append(out, account)
	}
	return out, nil
}
