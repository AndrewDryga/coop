package loop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// A private worker cannot see .agent/runs. Give the wrappers a scratch
// file in its independent store. Never mount the host ledger or let the
// worker replace rows already recorded by another attempt.
func (c *Control) runPrivateAgent(gate *box.GateCheckout, spec box.RunSpec) (int, error) {
	if c.peerLedger && spec.ConsultLead != "" && spec.RunID == c.runID && spec.PolicyRepo != "" && spec.Repo == gate.Dir() {
		key, finish, err := preparePeerDraft(c.peerFile, gate.OpenPeerStore, c.runID)
		warn := func(err error) {
			if err != nil && spec.Stderr != nil {
				fmt.Fprintln(spec.Stderr, "Could not record peer usage:", err)
			}
		}
		if err != nil {
			warn(err)
		} else {
			spec.ExtraArgs = append(spec.ExtraArgs, "-e", "COOP_PEER_DRAFT="+key)
			defer func() { warn(finish()) }()
		}
	}
	if c.boxRun != nil {
		return c.boxRun(spec)
	}
	return gate.Run(c.cfg, c.rt, spec)
}

const peerDraftLimit = 1 << 20

func ledgerBytes(f *os.File) ([]byte, error) {
	if f == nil {
		return nil, errors.New("missing peer ledger")
	}
	info, err := f.Stat()
	named, lookup := os.Lstat(f.Name())
	if err != nil || lookup != nil || !os.SameFile(info, named) || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Size() > peerDraftLimit {
		return nil, errors.New("peer usage target changed")
	}
	data, err := io.ReadAll(io.NewSectionReader(f, 0, peerDraftLimit+1))
	if err != nil || int64(len(data)) != info.Size() {
		return nil, errors.New("peer usage history changed")
	}
	return data, nil
}

func preparePeerDraft(ledger *os.File, openStore func() (*os.File, error), run string) (string, func() error, error) {
	previous, err := ledgerBytes(ledger)
	if err != nil {
		return "", nil, err
	}
	seed, err := peerHealth(run, previous)
	if err != nil {
		return "", nil, err
	}
	store, err := openStore()
	if err != nil {
		return "", nil, err
	}
	key := randid.Hex(12)
	file := "coop-peers-" + key
	fd, err := unix.Openat(int(store.Fd()), file, unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_CREAT|unix.O_EXCL|unix.O_RDWR, 0600)
	if err != nil {
		store.Close()
		return "", nil, err
	}
	draft := os.NewFile(uintptr(fd), file)
	closeDraft := func() {
		defer store.Close()
		defer draft.Close()
		current, err := safefile.OpenRegular(store, file)
		if err != nil {
			return
		}
		defer current.Close()
		held, first := draft.Stat()
		named, second := current.Stat()
		if first == nil && second == nil && os.SameFile(held, named) {
			_ = unix.Unlinkat(int(store.Fd()), file, 0)
		}
	}
	if _, err := draft.Write(seed); err != nil {
		closeDraft()
		return "", nil, err
	}
	return key, func() error {
		defer closeDraft()
		data, err := io.ReadAll(io.NewSectionReader(draft, 0, peerDraftLimit+1))
		if err != nil || len(data) > peerDraftLimit || !bytes.HasPrefix(data, seed) {
			return errors.New("peer usage history changed")
		}
		rows := data[len(seed):]
		if len(rows) == 0 {
			return nil
		}
		if _, err := peerHealth(run, rows); err != nil {
			return err
		}
		current, err := ledgerBytes(ledger)
		if err != nil || !bytes.Equal(current, previous) || len(current)+len(rows) > peerDraftLimit {
			return errors.New("peer usage history changed")
		}
		_, err = ledger.Write(rows)
		return err
	}, nil
}

// Only a permanent failure for this invocation influences the next
// attempt. Never send the earlier messages or usage data back to a box.
func peerHealth(run string, rows []byte) ([]byte, error) {
	invalid := errors.New("invalid peer usage rows")
	if !safeRunID(run) || len(rows) > peerDraftLimit {
		return nil, invalid
	}
	var seed bytes.Buffer
	for len(rows) > 0 {
		var line []byte
		var complete bool
		line, rows, complete = bytes.Cut(rows, []byte("\n"))
		var rec struct {
			PeerRecord
			Run       string `json:"run"`
			Permanent *bool  `json:"permanent"`
		}
		if !complete || len(line) > 4096 || json.Unmarshal(line, &rec) != nil || rec.Run != run || rec.Provider == "" || rec.In < 0 || rec.Out < 0 {
			return nil, invalid
		}
		switch rec.Kind {
		case "":
		case "role_health":
			if rec.Permanent == nil || rec.Target == "" || rec.Outcome == "" {
				return nil, invalid
			}
			if *rec.Permanent {
				if err := json.NewEncoder(&seed).Encode(map[string]any{"kind": "role_health", "run": run, "target": rec.Target, "permanent": true}); err != nil {
					return nil, err
				}
			}
		default:
			return nil, invalid
		}
	}
	return seed.Bytes(), nil
}
