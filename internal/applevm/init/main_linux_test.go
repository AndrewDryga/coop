//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServiceMountOrder(t *testing.T) {
	for _, order := range [][]string{{"/app/config", "/app"}, {"/app", "/app/config"}} {
		mounts := []map[string]any{{"destination": "/apple"}, {"destination": "/app/data"}}
		for _, dest := range order {
			mounts = addServiceMount(mounts, map[string]any{"destination": dest})
		}
		if len(mounts) != 4 || mounts[0]["destination"] != "/apple" || mounts[1]["destination"] != "/app" ||
			mounts[2]["destination"] != "/app/data" || mounts[3]["destination"] != "/app/config" {
			t.Fatalf("mounts: %v", mounts)
		}
	}
}

func TestPrivateFolderCoverRejectsChangedMounts(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "real", "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "other"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".", "../outside", "link", "link/sub", "other", "missing"} {
		if err := cover(root, rel, "", true); err == nil {
			t.Fatalf("accepted %q as a directory", rel)
		}
	}
	const dst = "/repo/.next"
	shares := map[string]string{"/repo": root, dst: "/run/virtiofs/private"}
	for _, mount := range []string{
		`[]`,
		`[{"destination":"/repo/.next","source":"/run/virtiofs/other","options":["bind"]}]`,
		`[{"destination":"/repo/.next","source":"/run/virtiofs/private","options":["ro"]}]`,
	} {
		name := filepath.Join(root, "config.json")
		want := "invalid VM private folder binding"
		if mount == "[]" {
			want = "missing VM covers"
		}
		if err := installCovers(name, []byte(`{"mounts":`+mount+`}`), shares, []string{"/repo"}, nil, []string{dst}); err == nil || err.Error() != want {
			t.Fatalf("private binding %s: got %v, want %s", mount, err, want)
		}
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatal("rewrote a rejected mount plan")
		}
	}
}

// Local test suites leave tens of thousands of closed connections, over 1 MiB of table. They must not
// cost the run its record of the live ones beside them.
func TestLiveSocketsDropsOnlyClosedConnections(t *testing.T) {
	const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	row := func(state string) string {
		return "   0: 0100007F:1F90 0100007F:C350 " + state + " 00000000:00000000 00:00000000 00000000     0        0 7 1 0 20 4 30 10 -1\n"
	}
	live := header + row("01") + row("0A") + row("08")
	table := header + strings.Repeat(row("06"), 30_000) + row("01") + row("0A") + strings.Repeat(row("06"), 10) + row("08")
	if len(table) <= 1<<20 {
		t.Fatal("the table is under the old limit")
	}
	if got := string(liveSockets(strings.NewReader(table))); got != live {
		t.Fatalf("kept %d bytes, want the header and the three live rows:\n%.600s", len(got), got)
	}
	for name, table := range map[string]string{
		"last row cut short": header + strings.TrimSuffix(row("01"), "\n"),
		"too many live rows": header + strings.Repeat(row("01"), 10_000),
		"past the bound":     header + strings.Repeat(row("06"), (64<<20)/len(row("06"))+1),
	} {
		if got := liveSockets(strings.NewReader(table)); got != nil {
			t.Errorf("%s: kept %d bytes, want no table", name, len(got))
		}
	}
}
