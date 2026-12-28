package main

import (
	"os"
	"path"
	"strings"
	"testing"
)

// Every supported host's archive has a reviewed digest at the version Make pins.
func TestReleaseAssetHasAReviewedDigestOnEveryHost(t *testing.T) {
	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	_, version, _ := strings.Cut(string(makefile), "\nSHELLCHECK_VERSION := ")
	version, _, _ = strings.Cut(version, "\n")
	for _, host := range [][2]string{{"linux", "amd64"}, {"linux", "arm64"}, {"darwin", "amd64"}, {"darwin", "arm64"}} {
		asset, err := releaseAsset(version, host[0], host[1])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(asset.Checksums, "  "+path.Base(asset.URL)+"\n") {
			t.Errorf("checksums.txt has no digest for %s", path.Base(asset.URL))
		}
	}
	if _, err := releaseAsset(version, "windows", "amd64"); err == nil {
		t.Error("an unsupported host was accepted")
	}
}
