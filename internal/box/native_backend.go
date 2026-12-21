package box

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
)

// SaveBackendAccount binds account to an inference server that is not the provider's own. files is
// the adapter's canonical account record; it is validated here as every later read validates it.
// An account that already holds another sign-in is replaced, as a fresh coop login replaces it.
func SaveBackendAccount(ctx context.Context, cfg *config.Config, provider, account string, files map[string][]byte) error {
	ag, ok := agents.Get(provider)
	if !ok {
		return errors.New("unknown account provider")
	}
	record, err := normalizeNativeAccount(ag, files)
	if err != nil {
		return err
	}
	if state, err := ag.NativeCredentials().Inspect(record.Artifacts, time.Now()); err != nil || state.Backend == nil {
		return errors.New("not an inference server account")
	}
	_, _, err = replaceAccountAuthority(ctx, cfg, nativeAccountSpec(ag), account, record)
	return err
}

// AccountBackend is the inference server account is bound to, or nil for an account that signs in
// to the provider itself. It returns no key. An account that cannot be read is not a backend
// account here: its launch reports what is wrong with it. A caller that decides where a run may
// go uses AccountBackendKnown, which says when the account could not be read.
func AccountBackend(cfg *config.Config, provider, account string) *agents.NativeBackend {
	backend, _ := AccountBackendKnown(cfg, provider, account)
	return backend
}

// AccountBackendKnown is AccountBackend with whether the answer was read. known is false when the
// record is busy or unreadable, so a caller can keep such an account out of a rotation instead
// of treating it as an ordinary sign-in.
func AccountBackendKnown(cfg *config.Config, provider, account string) (backend *agents.NativeBackend, known bool) {
	ag, ok := agents.Get(provider)
	if !ok || ag.NativeCredentials().Inspect == nil {
		return nil, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	record, exists, err := readActiveNativeAccount(ctx, cfg.NativeAuthorityConfig(), ag, account)
	if exists && accountBusy(err) {
		// Another process holds the account: usually a renewal, which a backend account never has.
		// The kind of account is read from the published record without the lock, so a busy
		// sign-in stays usable and a busy backend account still reads as one.
		root := &accountAuthorityRoot{path: filepath.Join(cfg.NativeAuthorityConfig().ConfigDir, ag.Name(), "credentials", account)}
		record, err = root.read(nativeAccountSpec(ag), account)
		if err == nil && record == nil {
			return nil, false
		}
	}
	if err != nil {
		return nil, false
	}
	if !exists || record == nil || record.Revoked {
		return nil, true
	}
	state, err := ag.NativeCredentials().Inspect(record.Artifacts, time.Now())
	if err != nil {
		return nil, false
	}
	return state.Backend, true
}
