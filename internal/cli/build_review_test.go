package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestDesktopBuildReviewRejectsExpiredAndWrongAnswers(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if confirmBuild(ctx, strings.NewReader("exact\n"), "exact") {
		t.Fatal("expired")
	}
	for _, s := range []string{"", "yes\n", "exact", "wrong\nexact\n"} {
		if confirmBuild(t.Context(), strings.NewReader(s), "exact") {
			t.Fatalf("accepted %q", s)
		}
	}
	if !confirmBuild(t.Context(), strings.NewReader("exact\n"), "exact") {
		t.Fatal("lost confirmation")
	}
}

func TestDesktopBuildReviewHoldsOnlyOneSnapshot(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".agent"), 0755); err != nil {
		t.Fatal(err)
	}
	dockerfile := filepath.Join(repo, ".agent", "Dockerfile")
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(dockerfile, "ARG COOP_BASE_IMAGE\nFROM ${COOP_BASE_IMAGE}\n")
	docker := fakeDocker(t)
	write(docker, "#!/bin/sh\n[ \"$1\" = info ] || exit 1\necho test-daemon\n")
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir(), BoxHome: t.TempDir()}, rt: runtime.Runtime{Name: docker}, rtSet: true}
	var previous string
	for _, test := range []string{"cancel", "replay", "source", "runtime", "saved"} {
		t.Run(test, func(t *testing.T) {
			input, answer := io.Pipe()
			output, send := io.Pipe()
			defer input.Close()
			defer output.Close()
			defer answer.Close()
			done := make(chan error, 1)
			go func() {
				_, err := a.desktopBuildReview(repo, true, input, send)
				send.Close()
				done <- err
			}()
			var review struct {
				Token, Directory string
				Changes          []json.RawMessage
			}
			decoder := json.NewDecoder(output)
			if err := decoder.Decode(&review); err != nil {
				answer.Close()
				t.Fatalf("preview: %v (%v)", err, <-done)
			}
			if review.Token == "" || previous == review.Token || len(review.Changes) == 0 || review.Directory == "" {
				t.Fatal("missing or repeated review")
			}
			token, want := review.Token, "changed"
			switch test {
			case "cancel":
				answer.Close()
				want = "closed"
			case "replay":
				token = previous
				want = "closed"
			case "source":
				write(filepath.Join(repo, "extra.txt"), "new")
			case "saved":
				write(filepath.Join(review.Directory, "extra.txt"), "altered")
			case "runtime":
				write(docker, "#!/bin/sh\necho different-daemon\n")
			}
			previous = review.Token
			if test != "cancel" {
				if _, err := io.WriteString(answer, token+"\n"); err != nil {
					t.Fatal(err)
				}
			}
			var got string
			if err := decoder.Decode(&got); err != nil || got != want {
				t.Fatalf("status %q (%v)", got, err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(review.Directory); !os.IsNotExist(err) {
				t.Fatal("review folder survived")
			}
		})
	}
}
