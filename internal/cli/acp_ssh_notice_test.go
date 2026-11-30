package cli

import (
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpproxy"
)

// An editor session's box says an SSH question waits on the pipe its supervisor gave it, and the
// editor is told the same line once. The words about the launch lock keep working around it. A
// spare box the session is not on says so too, labelled as not the session's own.
func TestEditorHearsAWaitingSSHQuestion(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer write.Close()
	t.Setenv(acpLaunchWaitEnv, strconv.Itoa(int(write.Fd())))
	notice := acpSSHNoticeReporter()
	report, _ := acpLaunchWaitReporter()
	if notice == nil || report == nil {
		t.Fatal("no reporter")
	}
	h := newBoxWaitHarness(t)
	child := &acpproxy.Child{}
	h.w.started(child)
	h.w.follow(child, read)
	line := `coop: run 1a2b3c4d: deploy.example.com asks to sign in as "deploy" with your key SHA256:abc. Answer on the host with: coop approve`
	report(true)
	notice(line)
	report(false)
	deadline := time.Now().Add(5 * time.Second)
	for {
		var notices []string
		h.read(func() { notices = slices.Clone(h.notices) })
		if len(notices) == 1 && notices[0] == line && !h.w.waitsForLock(child) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("editor told %q, waits=%v", notices, h.w.waitsForLock(child))
		}
		time.Sleep(time.Millisecond)
	}

	parkedRead, parkedWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer parkedWrite.Close()
	h.w.follow(&acpproxy.Child{}, parkedRead)
	if _, err := parkedWrite.Write(acpSSHQuestionWord(line)); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		var notices []string
		h.read(func() { notices = slices.Clone(h.notices) })
		if len(notices) == 2 && notices[1] == acpParkedSSHQuestion+line {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("editor told %q", notices)
		}
	}

	t.Setenv(acpLaunchWaitEnv, "")
	if acpSSHNoticeReporter() != nil {
		t.Fatal("a child with no supervisor got a reporter")
	}
}

// A line too long for one atomic pipe write is cut, on a character boundary, never split across
// writes another word could land between.
func TestSSHQuestionWordFitsOneWrite(t *testing.T) {
	long := strings.Repeat("é", 400)
	word := acpSSHQuestionWord(long)
	if len(word) > 512 || word[0] != acpSSHQuestion {
		t.Fatalf("word of %d bytes", len(word))
	}
	text, err := readACPSSHQuestion(strings.NewReader(string(word[1:])))
	if err != nil || !strings.HasPrefix(long, string(text)) || !strings.HasSuffix(string(text), "é") {
		t.Fatalf("read %q, %v", text, err)
	}
	if _, err := readACPSSHQuestion(strings.NewReader("\xff\xff")); err == nil {
		t.Fatal("an oversized length was read")
	}
	if _, err := readACPSSHQuestion(strings.NewReader("\x00\x05ab")); err != io.ErrUnexpectedEOF {
		t.Fatalf("a short line = %v", err)
	}
}
