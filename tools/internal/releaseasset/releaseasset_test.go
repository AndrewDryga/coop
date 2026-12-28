package releaseasset

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func archiveOf(t *testing.T, header tar.Header, body []byte) ([]byte, string) {
	t.Helper()
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	tw := tar.NewWriter(gz)
	header.Size = int64(len(body))
	if err := tw.WriteHeader(&header); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(data.Bytes())
	return data.Bytes(), hex.EncodeToString(hash[:])
}

func TestVerifiedBinaryChecksDigestAndExtractsOnlyExecutable(t *testing.T) {
	body := []byte("reviewed executable")
	for _, member := range []string{"trivy", "shellcheck-v0.11.0/shellcheck"} {
		asset := Asset{Tool: "Tool", Member: member, MaxBinary: int64(len(body))}
		data, want := archiveOf(t, tar.Header{Name: member, Typeflag: tar.TypeReg}, body)
		if bin, err := asset.verifiedBinary(data, want); err != nil || !bytes.Equal(bin, body) {
			t.Fatalf("%s: binary=%q error=%v", member, bin, err)
		}
		if _, err := asset.verifiedBinary(data, "wrong"); err == nil {
			t.Fatal("unverified archive accepted")
		}
		other := asset
		other.Member = "shellcheck-v0.10.0/shellcheck"
		if _, err := other.verifiedBinary(data, want); err == nil {
			t.Fatal("an archive of another version was accepted")
		}
		small := asset
		small.MaxBinary--
		if _, err := small.verifiedBinary(data, want); err == nil {
			t.Fatal("an executable over the size limit was accepted")
		}
		link, want := archiveOf(t, tar.Header{Name: member, Typeflag: tar.TypeSymlink, Linkname: "/outside"}, nil)
		if bin, err := asset.verifiedBinary(link, want); err == nil {
			t.Fatalf("%s: a link was accepted: %q", member, bin)
		}
	}
}

func TestInstallReplacesTheToolOnlyWithTheReviewedArchive(t *testing.T) {
	body := []byte("reviewed executable")
	data, want := archiveOf(t, tar.Header{Name: "tool", Typeflag: tar.TypeReg}, body)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tool.tar.gz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "bin")
	dest := filepath.Join(dir, "tool")
	asset := Asset{Tool: "Tool", URL: server.URL + "/v1/tool.tar.gz", Checksums: want + "  tool.tar.gz\n",
		Member: "tool", MaxArchive: 1 << 20, MaxBinary: 1 << 20}
	if err := asset.Install(dest); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Asset){
		"wrong digest":      func(a *Asset) { a.Checksums = "00  tool.tar.gz\n" },
		"no digest":         func(a *Asset) { a.Checksums = "" },
		"missing release":   func(a *Asset) { a.URL = server.URL + "/v2/tool.tar.gz" },
		"truncated archive": func(a *Asset) { a.MaxArchive = 10 },
	} {
		bad := asset
		change(&bad)
		if err := bad.Install(dest); err == nil {
			t.Errorf("%s: installed", name)
		}
	}
	if err := asset.Install(""); err == nil {
		t.Error("installed without a destination")
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("installed %q, %v", got, err)
	}
	if info, err := os.Stat(dest); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("left files behind: %v, %v", entries, err)
	}
}
