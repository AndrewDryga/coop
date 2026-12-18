package scaffold

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/prose"
)

// The two lines that delimit what coop init --add-instructions adds to a project's own AGENTS.md.
// Everything outside them is the project's text, which Coop never edits. The first line is
// InstructionsStart, then " sha256:", the hash of every line between the two, and " -->". A
// section whose lines still give the hash on its first line is one nobody edited, so a Coop that
// writes a different text can offer to replace it.
const (
	InstructionsStart = "<!-- coop:instructions:start"
	InstructionsEnd   = "<!-- coop:instructions:end -->"
)

// instructionsStartLine finds the first line of a section and the hash it records.
var instructionsStartLine = regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(InstructionsStart) + ` sha256:([0-9a-f]{64}) -->\n`)

// instructionsSum is the hash a section's first line records: of the lines between the two
// delimiter lines, each with its line end.
func instructionsSum(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// uneditedSection finds the one delimited section in own and reports where it starts and ends
// (the last line's end is left out) when its lines give the hash its first line records. Any
// other shape is not Coop's to replace: an edited line, a missing or repeated delimiter, a
// delimiter that is not a line of its own, or a first line with no hash.
func uneditedSection(own string) (start, end int, ok bool) {
	if strings.Count(own, "coop:instructions:") != 2 {
		return 0, 0, false
	}
	first := instructionsStartLine.FindStringSubmatchIndex(own)
	if first == nil {
		return 0, 0, false
	}
	// The body ends with the line end before the last line, so the search starts on the first
	// line's own line end: a section with no lines between the two has an empty body.
	last := strings.Index(own[first[1]-1:], "\n"+InstructionsEnd)
	if last < 0 {
		return 0, 0, false
	}
	bodyEnd := first[1] + last
	end = bodyEnd + len(InstructionsEnd)
	if rest := own[end:]; rest != "" && !strings.HasPrefix(rest, "\n") {
		return 0, 0, false
	}
	if instructionsSum(own[first[1]:bodyEnd]) != own[first[2]:first[3]] {
		return 0, 0, false
	}
	return first[0], end, true
}

// instructionSections are the headings of the template's sections a project's own AGENTS.md needs
// before agents can work Coop's queue: where to start, the task contract, the working state and the
// skills. The rest of the template is how one project chooses to build (the creed, the gate to fill
// in, taste), which a project with its own instructions has already written its own way.
var instructionSections = []string{"## BOOT", "## The contract", "## The .agent/ working state", "## Skills"}

// ErrInstructionsChanged refuses an addition to an AGENTS.md that no longer holds the bytes the
// person was shown. The caller asks for a new preview.
var ErrInstructionsChanged = errors.New("AGENTS.md changed after the preview")

// InstructionsProposal is what coop init --add-instructions would do to the project's AGENTS.md.
// With neither Add nor Reason there is nothing to add: the file is missing, so init writes
// Coop's own, or it already holds the sections.
type InstructionsProposal struct {
	// Text is the delimited section, the same for every project.
	Text string
	// Add is true when AGENTS.md lacks the section and Coop can write it: after the project's
	// text, or in place of Replaces.
	Add bool
	// Replaces is the section another Coop version wrote and nobody edited since, which the
	// addition replaces with Text. It is empty when the addition goes after the project's text.
	Replaces string
	// Reason is why Coop will not edit a file that lacks the section; the person adds Text by hand.
	Reason string
	// before is the file the proposal was worked out from. The addition refuses any other.
	before []byte
	// replaceAt is where Replaces starts in before.
	replaceAt int
}

// After is the whole file once the section is added: the project's bytes, a blank line, the
// section; or the project's bytes with Text where Replaces was.
func (p InstructionsProposal) After() string {
	if p.Replaces != "" {
		// Replaces has no final line end, so the file keeps the one it has there, or none.
		return string(p.before[:p.replaceAt]) + strings.TrimSuffix(p.Text, "\n") + string(p.before[p.replaceAt+len(p.Replaces):])
	}
	sep := "\n"
	switch {
	case len(p.before) == 0:
		sep = ""
	case !bytes.HasSuffix(p.before, []byte("\n")):
		sep = "\n\n"
	}
	return string(p.before) + sep + p.Text
}

// instructionsText is the delimited section and the heading line of each part of it.
func instructionsText() (string, []string) {
	data, _ := templates.ReadFile("templates/AGENTS.md")
	sections := map[string][]string{}
	current := ""
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "## ") {
			current = ""
			for _, want := range instructionSections {
				if strings.HasPrefix(line, want) {
					current = want
				}
			}
		}
		if current != "" {
			sections[current] = append(sections[current], line)
		}
	}
	out := []string{"<!-- co:op's instructions for agents, added by coop init --add-instructions. Your own text stays outside this section. -->"}
	var headings []string
	for _, want := range instructionSections {
		lines := sections[want]
		if len(lines) == 0 {
			continue
		}
		headings = append(headings, lines[0])
		out = append(out, "", strings.TrimRight(strings.Join(lines, "\n"), "\n"))
	}
	body := strings.Join(append(out, ""), "\n") + "\n"
	return InstructionsStart + " sha256:" + instructionsSum(body) + " -->\n" + body + InstructionsEnd + "\n", headings
}

// ProposeInstructions reads the project's AGENTS.md and says whether Coop's instructions can be
// added to it. It writes nothing. It never follows a link, reads no file hidden from the box, and
// leaves a file alone when it cannot tell where the section belongs. A section another Coop
// version wrote is replaced only while its lines give the hash on its first line.
func ProposeInstructions(repo string) InstructionsProposal {
	text, headings := instructionsText()
	p := InstructionsProposal{Text: text}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return p
	}
	defer root.Close()
	info, err := root.Lstat("AGENTS.md")
	switch {
	case errors.Is(err, os.ErrNotExist):
		return p
	case err == nil && info.Mode()&os.ModeSymlink != 0:
		p.Reason = "AGENTS.md is a link, and co:op edits only a regular file."
		return p
	}
	before, present, err := readProjectFile(root, "AGENTS.md", "AGENTS.md")
	if err != nil {
		// The reader's own refusal: a file hidden from the box, one over 1 MiB, a FIFO.
		reason := strings.TrimSuffix(err.Error(), ".") + "."
		p.Reason = prose.Start(reason)
		return p
	}
	if !present {
		return p
	}
	_ = before.dir.Close()
	if !utf8.Valid(before.data) {
		p.Reason = "AGENTS.md is not UTF-8 text."
		return p
	}
	own := string(before.data)
	if strings.Contains(own, "coop:instructions:") {
		// A section this Coop wrote, whole, is the repeated setup: nothing to add. One another
		// version wrote, whose lines still give the hash it recorded, holds nothing a person
		// wrote, so it can be replaced. Anything else between or around the two lines is
		// someone's edit, and replacing it could drop what they wrote.
		start, end, unedited := uneditedSection(own)
		switch {
		case unedited && own[start:end] == strings.TrimSuffix(text, "\n"):
		case unedited:
			p.Add, p.Replaces, p.before, p.replaceAt = true, own[start:end], before.data, start
		default:
			p.Reason = "AGENTS.md already has a co:op instructions section, and its text differs from the one this co:op adds."
		}
		return p
	}
	var found []string
	lines := strings.Split(own, "\n")
	for _, heading := range headings {
		for _, line := range lines {
			if strings.TrimRight(line, " \t\r") == heading {
				found = append(found, heading)
				break
			}
		}
	}
	switch {
	case len(found) == len(headings):
		// The file init wrote, or a person's edit of it.
	case len(found) > 0:
		p.Reason = fmt.Sprintf("AGENTS.md already has a section headed %q, and adding another would say it twice.", found[0])
	default:
		p.Add, p.before = true, before.data
	}
	return p
}

// AddInstructions appends the proposal's section to AGENTS.md, or puts it where the section it
// replaces was, and only in the file the proposal
// was worked out from: one that changed since returns ErrInstructionsChanged and stays as it is.
// The file is replaced by a staged copy, like init's other in-place edits, so its own bytes are the
// start of the new file and a failed write keeps the original.
func AddInstructions(repo string, p InstructionsProposal) error {
	if !p.Add {
		return nil
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return fmt.Errorf("open scaffold root %s: %w", repo, err)
	}
	defer root.Close()
	before, present, err := readProjectFile(root, "AGENTS.md", "AGENTS.md")
	if err != nil {
		return err
	}
	if !present {
		return ErrInstructionsChanged
	}
	defer before.dir.Close()
	if !bytes.Equal(before.data, p.before) {
		return ErrInstructionsChanged
	}
	return replaceProjectFile(before, filepath.Join(repo, "AGENTS.md"), []byte(p.After()), writeAndSync)
}
