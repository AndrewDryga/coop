package scaffold

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeInstructions(t *testing.T, repo, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
}

func readInstructions(t *testing.T, repo string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The section is cut from the template init writes, so a renamed template heading would silently
// drop a part of it: every part must be there, between the two delimiter lines.
func TestInstructionsTextHoldsEverySection(t *testing.T) {
	text, headings := instructionsText()
	if len(headings) != len(instructionSections) {
		t.Fatalf("headings = %q, want one for each of %q", headings, instructionSections)
	}
	if !strings.HasPrefix(text, InstructionsStart+"\n") || !strings.HasSuffix(text, "\n"+InstructionsEnd+"\n") {
		t.Errorf("the section is not delimited:\n%s", text)
	}
	for _, want := range append(headings, "coop tasks claim", "One implemented task = one commit", "`.agent/tasks/`") {
		if strings.Count(text, want) == 0 {
			t.Errorf("the section lacks %q", want)
		}
	}
	// What a project with its own instructions already decided its own way stays out.
	for _, own := range []string{"## How we build", "## The gate", "## Taste", "## Orchestration"} {
		if strings.Contains(text, own) {
			t.Errorf("the section carries %q", own)
		}
	}
}

// Opting in keeps the project's bytes as the start of the file, adds the section once, keeps the
// file's permissions, and a second setup finds nothing to add.
func TestAddInstructionsKeepsTheProjectsText(t *testing.T) {
	for name, own := range map[string]string{
		"ends with a newline": "# Mine\n\nRun `make test`.\n",
		"no final newline":    "# Mine\r\nRun make test",
		"empty":               "",
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			writeInstructions(t, repo, own)
			p := ProposeInstructions(repo)
			if !p.Add || p.Reason != "" {
				t.Fatalf("proposal = add %v, reason %q", p.Add, p.Reason)
			}
			if got := readInstructions(t, repo); got != own {
				t.Fatalf("the proposal changed the file: %q", got)
			}
			if err := AddInstructions(repo, p); err != nil {
				t.Fatal(err)
			}
			got := readInstructions(t, repo)
			if !strings.HasPrefix(got, own) || !strings.HasSuffix(got, p.Text) || strings.Count(got, p.Text) != 1 || got != p.After() {
				t.Errorf("after the addition the file is not the project's text then the section once:\n%q", got)
			}
			if own != "" && !strings.Contains(got[len(own):len(got)-len(p.Text)], "\n") {
				t.Errorf("the section does not start on its own line: %q", got[len(own):len(own)+8])
			}
			if info, err := os.Stat(filepath.Join(repo, "AGENTS.md")); err != nil || info.Mode().Perm() != 0o640 {
				t.Errorf("permissions = %v, %v", info.Mode().Perm(), err)
			}
			again := ProposeInstructions(repo)
			if again.Add || again.Reason != "" {
				t.Fatalf("second proposal = add %v, reason %q", again.Add, again.Reason)
			}
			if err := AddInstructions(repo, again); err != nil || readInstructions(t, repo) != got {
				t.Errorf("a second setup changed the file (%v)", err)
			}
		})
	}
}

// Nothing is offered for the file init writes, a person's edit of it, or a project with no file.
func TestProposeInstructionsOffersNothingWhereTheSectionsAre(t *testing.T) {
	stock, err := templates.ReadFile("templates/AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]*string{
		"no file":           nil,
		"stock":             ptr(string(stock)),
		"partly customized": ptr("# Our rules first\n\n" + strings.Replace(string(stock), "`<format-check> && <the strictest build/typecheck this stack has> && <tests>`", "`make check`", 1) + "\n## Ours\nMore.\n"),
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			if body != nil {
				writeInstructions(t, repo, *body)
			}
			if p := ProposeInstructions(repo); p.Add || p.Reason != "" || p.Text == "" {
				t.Errorf("proposal = add %v, reason %q", p.Add, p.Reason)
			}
		})
	}
}

func ptr(s string) *string { return &s }

// Where Coop cannot tell that an addition is safe it says why, keeps the text for the person to
// add, and writes nothing, even when asked to add.
func TestProposeInstructionsRefusesWhatItCannotPlace(t *testing.T) {
	text, headings := instructionsText()
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, repo string)
		reason string
	}{
		{"a link", func(t *testing.T, repo string) {
			if err := os.WriteFile(filepath.Join(repo, "real.md"), []byte("mine\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("real.md", filepath.Join(repo, "AGENTS.md")); err != nil {
				t.Fatal(err)
			}
		}, "AGENTS.md is a link"},
		{"a link out of the project", func(t *testing.T, repo string) {
			outside := filepath.Join(t.TempDir(), "outside.md")
			if err := os.WriteFile(outside, []byte("theirs\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(repo, "AGENTS.md")); err != nil {
				t.Fatal(err)
			}
		}, "AGENTS.md is a link"},
		{"a folder", func(t *testing.T, repo string) {
			if err := os.Mkdir(filepath.Join(repo, "AGENTS.md"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, "AGENTS.md must be a regular file."},
		{"hidden from the box", func(t *testing.T, repo string) {
			writeInstructions(t, repo, "mine\n")
			if err := os.WriteFile(filepath.Join(repo, ".coopignore"), []byte("AGENTS.md\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "hidden from the box"},
		{"over 1 MiB", func(t *testing.T, repo string) {
			writeInstructions(t, repo, strings.Repeat("x", maxReadBytes+1))
		}, "larger than 1 MiB"},
		{"not text", func(t *testing.T, repo string) { writeInstructions(t, repo, "mine\xff\n") }, "not UTF-8"},
		{"the section, edited", func(t *testing.T, repo string) {
			writeInstructions(t, repo, "mine\n\n"+strings.Replace(text, "One implemented task = one commit", "Commit as often as you like", 1))
		}, "its text differs"},
		{"the section, with its last line gone", func(t *testing.T, repo string) {
			writeInstructions(t, repo, "mine\n\n"+strings.TrimSuffix(text, InstructionsEnd+"\n"))
		}, "its text differs"},
		{"the section twice", func(t *testing.T, repo string) { writeInstructions(t, repo, "mine\n\n"+text+"\n"+text) }, "its text differs"},
		{"a heading of the section in the project's own text", func(t *testing.T, repo string) {
			writeInstructions(t, repo, "# Mine\n\n"+headings[len(headings)-1]+"\nWe have none.\n")
		}, "already has a section headed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			tc.setup(t, repo)
			before := snapshotTree(t, repo)
			p := ProposeInstructions(repo)
			if p.Add || !strings.Contains(p.Reason, tc.reason) || p.Text != text {
				t.Fatalf("proposal = add %v, reason %q; want a refusal naming %q", p.Add, p.Reason, tc.reason)
			}
			if err := AddInstructions(repo, p); err != nil {
				t.Errorf("AddInstructions on a refusal = %v", err)
			}
			if after := snapshotTree(t, repo); after != before {
				t.Errorf("a refusal changed the project:\n%s\nwas:\n%s", after, before)
			}
		})
	}
}

// snapshotTree is every entry under dir with its kind, link target and, for a small file, bytes.
func snapshotTree(t *testing.T, dir string) string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		line := p + " " + info.Mode().String()
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			line += " -> " + target
		case info.Mode().IsRegular() && info.Size() < 4096:
			data, _ := os.ReadFile(p)
			line += " " + string(data)
		case info.Mode().IsRegular():
			line += " " + info.ModTime().String()
		}
		out = append(out, line)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, "\n")
}

// The addition goes only into the file the person was shown. One edited since, replaced by a link
// or removed is left exactly as it is.
func TestAddInstructionsRefusesAFileChangedAfterThePreview(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, repo string){
		"edited": func(t *testing.T, repo string) { writeInstructions(t, repo, "mine\nand one more rule\n") },
		"removed": func(t *testing.T, repo string) {
			if err := os.Remove(filepath.Join(repo, "AGENTS.md")); err != nil {
				t.Fatal(err)
			}
		},
		"now a link": func(t *testing.T, repo string) {
			if err := os.Rename(filepath.Join(repo, "AGENTS.md"), filepath.Join(repo, "real.md")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("real.md", filepath.Join(repo, "AGENTS.md")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			writeInstructions(t, repo, "mine\n")
			p := ProposeInstructions(repo)
			if !p.Add {
				t.Fatalf("no proposal: %q", p.Reason)
			}
			change(t, repo)
			before := snapshotTree(t, repo)
			err := AddInstructions(repo, p)
			if err == nil || (name != "now a link" && !errors.Is(err, ErrInstructionsChanged)) {
				t.Errorf("AddInstructions = %v, want a refusal", err)
			}
			if after := snapshotTree(t, repo); after != before {
				t.Errorf("a refused addition changed the project:\n%s\nwas:\n%s", after, before)
			}
		})
	}
}

// A linked AGENTS.md is the project's own file, so setup keeps it as it keeps a regular one: the
// link and what it names stay exactly as they were, the rest of the project is set up, and the
// notice says why Coop's instructions were not added.
func TestInitKeepsALinkedInstructionsFile(t *testing.T) {
	for name, target := range map[string]string{
		"to a file in the project":      "docs/rules.md",
		"to a file outside the project": "",
		"to nothing":                    "missing.md",
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			named := filepath.Join(repo, "docs", "rules.md")
			if target == "" {
				named = filepath.Join(t.TempDir(), "rules.md")
				target = named
			}
			if err := os.MkdirAll(filepath.Dir(named), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(named, []byte("mine\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(repo, "AGENTS.md")); err != nil {
				t.Fatal(err)
			}
			for _, run := range []string{"first", "second"} {
				notices, err := Init(repo, "", nil, []string{"claude"})
				if err != nil {
					t.Fatalf("%s init over a linked AGENTS.md: %v", run, err)
				}
				if got, err := os.Readlink(filepath.Join(repo, "AGENTS.md")); err != nil || got != target {
					t.Fatalf("after the %s init AGENTS.md is no longer the project's link: %q, %v", run, got, err)
				}
				if data, err := os.ReadFile(named); err != nil || string(data) != "mine\n" {
					t.Fatalf("the %s init wrote through the link: %q, %v", run, data, err)
				}
				if _, err := os.Lstat(filepath.Join(repo, "missing.md")); err == nil {
					t.Fatalf("the %s init created the file the link names", run)
				}
				if _, err := os.Stat(filepath.Join(repo, ".agent", "tasks", "README.md")); err != nil {
					t.Fatalf("the %s init did not set the project up: %v", run, err)
				}
				var said []string
				for _, n := range notices {
					if n.Headline == "Coop kept your AGENTS.md" {
						said = append(said, n.Reason)
					}
				}
				// Said on the first setup only, like the notice for a regular file.
				if run == "first" && (len(said) != 1 || !strings.HasSuffix(said[0], "AGENTS.md is a link, and Coop edits only a regular file.")) {
					t.Errorf("the first init's notices do not give the reason: %q", said)
				}
				if run == "second" && len(said) != 0 {
					t.Errorf("the second init repeats the notice: %q", said)
				}
			}
		})
	}
}
