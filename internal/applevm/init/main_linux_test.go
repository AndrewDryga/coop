//go:build linux

package main

import (
	"os"
	"path/filepath"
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
