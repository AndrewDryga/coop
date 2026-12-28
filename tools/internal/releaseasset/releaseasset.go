// Package releaseasset installs one executable from a tool's release archive, and only when the
// archive's digest is one reviewed in this repository.
package releaseasset

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Asset names a release archive and the executable inside it.
type Asset struct {
	Tool       string // as messages name it, such as "ShellCheck"
	URL        string // its last element is the archive's name in Checksums
	Checksums  string // reviewed "<sha256>  <archive>" lines
	Member     string // the executable's path inside the archive
	MaxArchive int64
	MaxBinary  int64
}

// Install downloads the archive, checks it and puts its executable at dest, replacing it by rename.
func (a Asset) Install(dest string) error {
	if dest == "" {
		return errors.New("missing destination")
	}
	name := path.Base(a.URL)
	want := ""
	for line := range strings.Lines(a.Checksums) {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == name {
			want = fields[0]
		}
	}
	if want == "" {
		return fmt.Errorf("no reviewed checksum for %s", name)
	}
	client := &http.Client{Timeout: 5 * time.Minute}
	response, err := client.Get(a.URL)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s download: %s", a.lowerTool(), response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, a.MaxArchive))
	if err != nil {
		return err
	}
	bin, err := a.verifiedBinary(data, want)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), "."+a.lowerTool()+"-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(bin)
	if err := errors.Join(writeErr, tmp.Chmod(0755), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dest)
}

// verifiedBinary checks the archive's digest before reading it, then returns the one regular file
// at Member: a link or any other entry is never installed.
func (a Asset) verifiedBinary(data []byte, want string) ([]byte, error) {
	hash := sha256.Sum256(data)
	if hex.EncodeToString(hash[:]) != want {
		return nil, errors.New(a.lowerTool() + " archive checksum mismatch")
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	archive := tar.NewReader(gz)
	for {
		h, err := archive.Next()
		if err == io.EOF {
			return nil, errors.New(a.lowerTool() + " archive has no executable")
		}
		if err != nil {
			return nil, err
		}
		if h.Name != a.Member {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Size < 1 || h.Size > a.MaxBinary {
			return nil, errors.New("invalid " + a.Tool + " executable")
		}
		return io.ReadAll(archive)
	}
}

func (a Asset) lowerTool() string { return strings.ToLower(a.Tool) }
