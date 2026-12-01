package forkspace

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// CheckoutIndexFiles populates an unpublished checkout after read-tree.
// materialize may install a verified ordinary file and return true. Git owns
// every remaining entry, including symlinks, gitlinks, and checkout filters.
func CheckoutIndexFiles(list, checkout *exec.Cmd, materialize func(path, mode, oid string) (bool, error)) error {
	var missing bytes.Buffer
	err := VisitGitRecords(list, func(entry string) error {
		header, path, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 || fields[2] != "0" || !ValidObjectID(fields[1]) || !filepath.IsLocal(path) {
			return errors.New("invalid entry in staged checkout index")
		}
		if fields[0] == "100644" || fields[0] == "100755" {
			installed, err := materialize(path, fields[0], fields[1])
			if err != nil || installed {
				return err
			}
		}
		missing.WriteString(path)
		missing.WriteByte(0)
		return nil
	})
	if err != nil || missing.Len() == 0 {
		return err
	}
	checkout.Stdin = &missing
	return checkout.Run()
}

// VisitGitRecords streams a NUL-delimited host Git listing, including paths
// containing newlines. Stop Git if the visitor refuses an entry.
func VisitGitRecords(command *exec.Cmd, visit func(string) error) error {
	output, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	if err := command.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(output)
	scanner.Split(splitGitRecord)
	for scanner.Scan() {
		if err = visit(scanner.Text()); err != nil {
			break
		}
	}
	err = errors.Join(err, scanner.Err())
	if err != nil {
		_ = command.Process.Kill()
	}
	return errors.Join(err, command.Wait())
}

// MatchesGitBlob compares the raw working-tree bytes to the pinned Git object.
// Hydrated LFS and other checkout conversions can differ from their object.
func MatchesGitBlob(ctx context.Context, file *os.File, oid string, buffer []byte) (bool, error) {
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	var digest hash.Hash
	switch len(oid) {
	case sha1.Size * 2:
		digest = sha1.New()
	case sha256.Size * 2:
		digest = sha256.New()
	default:
		return false, errors.New("invalid Git blob ID")
	}
	fmt.Fprintf(digest, "blob %d%c", info.Size(), 0)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, err := file.Read(buffer)
		digest.Write(buffer[:n])
		if err == io.EOF {
			return hex.EncodeToString(digest.Sum(nil)) == oid, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// PathsWithCheckoutAttributes batches attribute resolution and uses the committed index before files
// exist on disk. Both callers use Unix LF checkout defaults. With those defaults,
// text and text=auto preserve the raw checkout bytes. Explicit CRLF, filters,
// ident and working-tree encodings still need Git.
func PathsWithCheckoutAttributes(list, attrs *exec.Cmd) (map[string]bool, error) {
	paths, err := list.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := list.Start(); err != nil {
		return nil, err
	}
	attrs.Stdin = paths
	result := map[string]bool{}
	var path, attribute string
	field := 0
	err = VisitGitRecords(attrs, func(record string) error {
		switch field {
		case 0:
			path = record
		case 1:
			attribute = record
		case 2:
			switch attribute {
			case "filter", "ident", "working-tree-encoding":
				result[path] = true
			case "eol":
				if record != "lf" {
					result[path] = true
				}
			}
		}
		field = (field + 1) % 3
		return nil
	})
	if err != nil {
		_ = list.Process.Kill()
	}
	if waitErr := list.Wait(); err != nil || waitErr != nil {
		return nil, errors.Join(err, waitErr)
	}
	if field != 0 {
		return nil, errors.New("incomplete Git attribute record")
	}
	return result, nil
}
