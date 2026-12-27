package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A launch refusal that names several hidden links reached coop up as its first line only: one link
// and no fix. coop up and an editor's box both print every line of it, once.
func TestLaunchRefusalKeepsEveryLine(t *testing.T) {
	refusal := ui.CommandFailed("A hidden link leads to a path that is not hidden",
		".env is a link to notes.txt.\nid_rsa is a link to docs/notes.txt.\nA file the host saves as .env would be written to notes.txt.",
		[2]string{"", "Replace each link with the file it leads to."})
	lines := []string{"A hidden link leads to a path that is not hidden", ".env is a link to notes.txt.", "id_rsa is a link to docs/notes.txt.",
		"A file the host saves as .env would be written to notes.txt.", "Replace each link with the file it leads to."}
	wrapped := &box.ComposeRefused{Verb: "run", File: "compose.yaml", Err: refusal}
	for name, run := range map[string]func() int{
		"coop up":  func() int { return reportExit(1, upFailed("compose.yaml", wrapped)) },
		"coop acp": func() int { return reportExit(stoppedQuietly(context.Background(), 1, wrapped)) },
	} {
		t.Run(name, func(t *testing.T) {
			var code int
			out := captureStderr(t, func() { code = run() })
			if code != 1 {
				t.Errorf("exit = %d, want 1", code)
			}
			for _, line := range lines {
				if strings.Count(out, line) != 1 {
					t.Errorf("%q printed %d times:\n%s", line, strings.Count(out, line), out)
				}
			}
		})
	}
	// Joined with a cleanup failure, coop up keeps its own block, which names both.
	custody := errors.New("filesystem custody retained at /state/coop-fs-1")
	var code int
	out := captureStderr(t, func() { code = reportExit(1, upFailed("compose.yaml", errors.Join(wrapped, custody))) })
	if code != 1 || !strings.Contains(out, "Could not start services") || !strings.Contains(out, ".env is a link to notes.txt.") || !strings.Contains(out, "id_rsa is a link to docs/notes.txt.") || !strings.Contains(out, custody.Error()) {
		t.Fatalf("exit %d, output:\n%s", code, out)
	}
}
