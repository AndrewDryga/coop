package forkspace

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

// A BlobReader hands back each blob's exact bytes, one after another from one Git run, under both
// views. A tree, an object the store lacks, or a blob over the caller's limit is an error, and
// every read after a failure fails too: the stream is no longer in step.
func TestBlobReaderReadsExactBytesAndRefusesWhatItCannot(t *testing.T) {
	repo := committedSetupRepo(t)
	text := []byte("first line\nno final newline")
	binary := []byte{0, 1, 2, '\n', '\n'}
	commitFile(t, repo, "text.txt", text)
	commitFile(t, repo, "binary.bin", binary)
	object := func(spec string) string { return strings.TrimSpace(string(readOut(t, repo, "rev-parse", spec))) }
	textID, binaryID, tree := object("HEAD:text.txt"), object("HEAD:binary.bin"), object("HEAD^{tree}")
	missing := strings.Repeat("0", len(textID))

	for name, open := range map[string]func(context.Context, string) (*BlobReader, error){"view": GitBlobs, "observation": ObserveBlobs} {
		t.Run(name, func(t *testing.T) {
			reader, err := open(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []struct {
				id      string
				content []byte
			}{{textID, text}, {binaryID, binary}, {textID, text}} {
				got, err := reader.Read(want.id, 1<<20)
				if err != nil || !bytes.Equal(got, want.content) {
					t.Fatalf("Read(%s) = %q, %v; want %q", want.id, got, err, want.content)
				}
			}
			if err := reader.Close(); err != nil {
				t.Fatalf("Close after good reads = %v", err)
			}

			for _, bad := range []struct {
				id    string
				limit int64
				want  string
			}{{tree, 1 << 20, "not a blob"}, {missing, 1 << 20, "missing"}, {textID, 3, "over the 3"}, {"HEAD", 1 << 20, "invalid object"}} {
				reader, err := open(t.Context(), repo)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := reader.Read(bad.id, bad.limit); err == nil || !strings.Contains(err.Error(), bad.want) {
					t.Fatalf("Read(%s, %d) = %v; want an error with %q", bad.id, bad.limit, err, bad.want)
				}
				if _, err := reader.Read(textID, 1<<20); err == nil {
					t.Fatal("a read after a failed one succeeded")
				}
				_ = reader.Close()
			}
		})
	}
}

// When a header alone is enough to refuse a blob, cat-file may still be
// writing more than fits in a pipe. Cleanup must finish before cancellation.
func TestBlobReaderRejectsLargeBlobWithoutWaitingForCancellation(t *testing.T) {
	repo := committedSetupRepo(t)
	commitFile(t, repo, "large", bytes.Repeat([]byte("x"), 4<<20))
	id := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD:large")))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, err := GitBlobs(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := reader.Read(id, 1024); err == nil || !strings.Contains(err.Error(), "over the 1024") {
		t.Fatalf("expected the size refusal, got %v", err)
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("reader waited for cancellation after refusing a blob: %v", err)
	}
}

func TestReviewBlobChecksTheRangeBeforeReturningBytes(t *testing.T) {
	repo := committedSetupRepo(t)
	object := func(spec string) string { return strings.TrimSpace(string(readOut(t, repo, "rev-parse", spec))) }
	commitFile(t, repo, "unchanged", []byte("same"))
	commitFile(t, repo, "image", []byte("before"))
	base, before := object("HEAD"), object("HEAD:image")
	commitFile(t, repo, "image", []byte("middle"))
	middle := object("HEAD:image")
	commitFile(t, repo, "image", []byte("after\x00"))
	tip, after := object("HEAD"), object("HEAD:image")
	for id, want := range map[string]string{before: "before", middle: "middle", after: "after\x00"} {
		got, err := ReviewBlob(t.Context(), repo, base, tip, id, 6)
		if err != nil || string(got) != want {
			t.Fatalf("got %q, %v for %s", got, err, id)
		}
	}
	for _, id := range []string{object("HEAD:unchanged"), "HEAD:image", tip, after, after[:7]} {
		if got, err := ReviewBlob(t.Context(), repo, base, tip, id, 5); err == nil || got != nil {
			t.Fatalf("unexpected read %s: %q, %v", id, got, err)
		}
	}
}

func TestWriteReviewCommitOnlyShowsForkCommits(t *testing.T) {
	repo := committedSetupRepo(t)
	object := func(spec string) string { return strings.TrimSpace(string(readOut(t, repo, "rev-parse", spec))) }
	base := object("HEAD")
	commitFile(t, repo, "image.png", []byte("binary\x00"))
	tip, blob := object("HEAD"), object("HEAD:image.png")
	var out bytes.Buffer
	if err := WriteReviewCommit(t.Context(), repo, base, tip, tip, &out); err != nil || !strings.Contains(out.String(), ".."+blob) {
		t.Fatalf("diff: %q, %v", out.String(), err)
	}
	for _, id := range []string{base, blob, "HEAD"} {
		out.Reset()
		if err := WriteReviewCommit(t.Context(), repo, base, tip, id, &out); err == nil || out.Len() != 0 {
			t.Fatalf("unexpected commit %s: %q, %v", id, out.String(), err)
		}
	}
}
