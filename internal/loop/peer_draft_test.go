package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrivatePeerLedger(t *testing.T) {
	const first = "{\"kind\":\"role_health\",\"run\":\"trial\",\"provider\":\"codex\",\"target\":\"codex:one\",\"permanent\":true,\"outcome\":\"failed\",\"cause\":\"earlier error\"}\n"
	const usage = "{\"run\":\"trial\",\"provider\":\"codex\",\"in\":17,\"out\":3}\n"
	for _, scenario := range []string{"two attempts", "wrong run", "partial", "health", "changed prefix", "replacement", "permissions"} {
		t.Run(scenario, func(t *testing.T) {
			repo, work := t.TempDir(), t.TempDir()
			ledger, err := openPeerLedger(repo, "trial")
			if err != nil {
				t.Fatal(err)
			}
			defer ledger.Close()
			open := func() (*os.File, error) { return os.Open(work) }
			start := func() (string, func() error) {
				t.Helper()
				key, finish, err := preparePeerDraft(ledger, open, "trial")
				if err != nil {
					t.Fatal(err)
				}
				return filepath.Join(work, "coop-peers-"+key), finish
			}
			path, finish := start()
			if err := os.WriteFile(path, []byte(first+usage), 0600); err != nil {
				t.Fatal(err)
			}
			if err := finish(); err != nil {
				t.Fatal(err)
			}
			if scenario == "permissions" {
				if err := ledger.Chmod(0644); err != nil {
					t.Fatal(err)
				}
				if _, _, err := preparePeerDraft(ledger, open, "trial"); err == nil {
					t.Fatal("accepted public history")
				}
				return
			}
			path, finish = start()
			seed, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(seed), "codex:one") || strings.Contains(string(seed), "earlier error") || strings.Contains(string(seed), "17") {
				t.Fatalf("unexpected seed %q %v", seed, err)
			}
			next := usage
			switch scenario {
			case "wrong run":
				next = strings.ReplaceAll(usage, "trial", "other")
			case "partial":
				next = usage[:len(usage)-1]
			case "health":
				next = strings.ReplaceAll(first, "true", "null")
			case "changed prefix":
				seed = nil
			case "replacement":
				if err := os.Rename(ledger.Name(), ledger.Name()+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(ledger.Name(), []byte(first+usage), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(path, append(seed, next...), 0600); err != nil {
				t.Fatal(err)
			}
			if err := finish(); (err == nil) != (scenario == "two attempts") {
				t.Fatalf("finish: %v", err)
			}
			want := first + usage
			if scenario == "two attempts" {
				want += usage
			}
			if got, err := os.ReadFile(ledger.Name()); err != nil || string(got) != want {
				t.Fatalf("unexpected ledger %q %v", got, err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("draft survived")
			}
		})
	}
}
