package forkspace

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/safefile"
)

func indexHashBytes(records [][]byte) int {
	width := 20
	for _, record := range records {
		key, value, _ := bytes.Cut(record, []byte{'\n'})
		if bytes.EqualFold(key, []byte("extensions.objectformat")) && bytes.EqualFold(value, []byte("sha256")) {
			width = 32
		}
	}
	return width
}

func (v *gitView) checkLiveIndex(ctx context.Context) error {
	root, err := safefile.OpenRoot(v.gitDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return v.splitIndex(ctx, root, false)
}

// Git refreshes the mtime of a split index's base even on reads. Observations
// copy just the referenced base beside the private index. Operational Git
// needs the real index and checks that same base before passing it to Git.
func (v *gitView) splitIndex(ctx context.Context, root *os.File, snapshot bool) error {
	// Avoid a second pass over an ordinary index. Stale bases can outlive
	// many updates, so their presence alone never makes them authoritative.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := root.Readdirnames(64)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			if len(name) == len("sharedindex.")+2*v.hashBytes && strings.EqualFold(name[:len("sharedindex.")], "sharedindex.") {
				return v.indexBase(ctx, root, snapshot)
			}
		}
	}
}

func (v *gitView) indexBase(ctx context.Context, root *os.File, snapshot bool) error {
	var index *os.File
	var err error
	if snapshot {
		index, err = os.Open(filepath.Join(v.dir, "index"))
	} else {
		index, err = safefile.OpenRegular(root, "index")
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	if err != nil {
		return err
	}
	defer index.Close()
	info, err := index.Stat()
	if err != nil {
		return err
	}
	if info.Size() > gitStoreFileLimit {
		return gitFileTooLarge(filepath.Join(v.gitDir, "index"), info.Size(), gitStoreFileLimit)
	}
	payload := io.LimitReader(index, info.Size()-int64(v.hashBytes))
	name, err := splitIndexName(&gitMetadataReader{ctx: ctx, reader: payload}, v.hashBytes)
	if err != nil {
		return fmt.Errorf("read Git index extensions: %w", err)
	}
	if name == "" {
		return nil
	}
	limit := int64(gitStoreFileLimit) - info.Size()
	if snapshot {
		return copyGitMetadataFile(ctx, root, name, filepath.Join(v.dir, name), limit)
	}
	base, err := safefile.OpenRegular(root, name)
	if err != nil {
		return err
	}
	defer base.Close()
	stat, err := base.Stat()
	if err == nil && stat.Size() > limit {
		return gitFileTooLarge(filepath.Join(v.gitDir, name), stat.Size(), limit)
	}
	return err
}

// Follow gitformat-index to the link extension without interpreting file
// names or rebuilding the entries. Git validates the copied pair and keeps
// the original flags, merge stages and intent-to-add entries.
func splitIndexName(src io.Reader, hashBytes int) (string, error) {
	r := bufio.NewReader(src)
	var header [12]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return "", err
	}
	version := binary.BigEndian.Uint32(header[4:])
	if string(header[:4]) != "DIRC" || version < 2 || version > 4 {
		return "", os.ErrInvalid
	}
	for range binary.BigEndian.Uint32(header[8:]) {
		// Ten stat fields, the object ID and the flags word.
		length := 40 + hashBytes + 2
		fixed, err := r.Peek(length)
		if err != nil {
			return "", err
		}
		if fixed[length-2]&0x40 != 0 {
			length += 2
		}
		if _, err := r.Discard(length); err != nil {
			return "", err
		}
		if version == 4 {
			// Prefix compression starts with a variable-length strip count.
			for {
				b, err := r.ReadByte()
				if err != nil {
					return "", err
				}
				if b&0x80 == 0 {
					break
				}
			}
		}
		for {
			part, err := r.ReadSlice(0)
			length += len(part)
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if err != nil {
				return "", err
			}
			break
		}
		if version != 4 {
			if _, err := r.Discard(-length & 7); err != nil {
				return "", err
			}
		}
	}
	for {
		if _, err := io.ReadFull(r, header[:8]); err != nil {
			if errors.Is(err, io.EOF) {
				return "", nil
			}
			return "", err
		}
		n := int64(binary.BigEndian.Uint32(header[4:8]))
		if string(header[:4]) == "link" {
			if n < int64(hashBytes) {
				return "", os.ErrInvalid
			}
			id := make([]byte, hashBytes)
			if _, err := io.ReadFull(r, id); err != nil {
				return "", err
			}
			if len(bytes.Trim(id, "\x00")) == 0 {
				return "", nil
			}
			return "sharedindex." + hex.EncodeToString(id), nil
		}
		if _, err := io.CopyN(io.Discard, r, n); err != nil {
			return "", err
		}
	}
}
