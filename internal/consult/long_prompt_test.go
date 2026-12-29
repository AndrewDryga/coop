package consult

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// longPromptBox is a box whose stub clients save the prompt they get and the size of their arguments.
type longPromptBox struct {
	t   *testing.T
	dir string
	env []string
}

func newLongPromptBox(t *testing.T, peers, ladder string) *longPromptBox {
	t.Helper()
	dir := t.TempDir()
	writeConsultWrapper(t, filepath.Join(dir, "coop-consult"))
	replies := map[string]string{
		"claude":      `echo '{"type":"result","is_error":false,"result":"PEER_REPLY"}'`,
		"codex":       `echo '{"type":"thread.started","thread_id":"thread-1"}'; echo '{"type":"item.completed","item":{"type":"agent_message","text":"PEER_REPLY"}}'`,
		"antigravity": agyReply("PEER_REPLY"),
		"grok":        `echo '{"type":"text","data":"PEER_REPLY"}'; echo '{"type":"end"}'`,
	}
	for peer, reply := range replies {
		name := peerBinary(t, peer)
		writeStub(t, dir, name, `echo "$*" >"$TMPDIR/`+name+`.argv"
file= last=
for arg do
	last=$arg
	printf '%s' "$arg" | wc -c >>"$TMPDIR/argument-sizes"
	[ "$file" != next ] || file=$arg
	[ "$arg" != --prompt-file ] || file=next
done
cat ${file:+"$file"} >"$TMPDIR/`+name+`.prompt"
printf '%s' "$last" >"$TMPDIR/`+name+`.last"
if [ -e "$TMPDIR/`+name+`.limited" ]; then echo "usage limit reached" >&2; exit 9; fi
`+reply)
	}
	env := append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TMPDIR="+dir, "COOP_PEERS="+peers)
	if ladder != "" {
		env = append(env, "COOP_CONSULT_LONG_TARGETS="+ladder)
	}
	return &longPromptBox{t: t, dir: dir, env: env}
}

// ask runs one consult with the question on stdin and returns its output and exit code.
func (b *longPromptBox) ask(target, mode, question string) (string, int) {
	b.t.Helper()
	cmd := exec.Command(filepath.Join(b.dir, "coop-consult"), target, mode)
	cmd.Env, cmd.Stdin = b.env, strings.NewReader(question)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		b.t.Fatal(err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

// prompt is what the peer was asked last on stdin or in a file, and argument its last argument. Both are
// "" when it was not started; a second read finds nothing.
func (b *longPromptBox) prompt(peer string) (file, argument string) {
	b.t.Helper()
	take := func(suffix string) string {
		path := filepath.Join(b.dir, peerBinary(b.t, peer)+suffix)
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		if err != nil {
			b.t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			b.t.Fatal(err)
		}
		return string(data)
	}
	file, argument = take(".prompt"), take(".last")
	if peer != "antigravity" || file == "" {
		return file, argument
	}
	var message struct {
		Message struct{ Content string }
	}
	if err := json.Unmarshal([]byte(file), &message); err != nil {
		b.t.Fatalf("agy's stdin is not one JSON message: %v", err)
	}
	return message.Message.Content, argument
}

func (b *longPromptBox) requireStartable() {
	b.t.Helper()
	data, err := os.ReadFile(filepath.Join(b.dir, "argument-sizes"))
	if err != nil {
		b.t.Fatal(err)
	}
	for _, field := range strings.Fields(string(data)) {
		if size, err := strconv.Atoi(field); err != nil || size >= linuxArgumentLimitBytes {
			b.t.Fatalf("a peer was started with an argument of %s bytes; Linux takes less than %d", field, linuxArgumentLimitBytes)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(b.dir, "coop-consult-LONG-*")); len(left) != 0 {
		b.t.Fatalf("prompt folder left behind: %q", left)
	}
}

func longQuestion(size int) string {
	const start, end = "START 'q' \"d\" $HOME `x` \\n é\n", "\nEND"
	return start + strings.Repeat("x", size-len(start)-len(end)) + end
}

func TestConsultPeerGetsALongPromptWhole(t *testing.T) {
	for _, peer := range allAgents {
		t.Run(peer, func(t *testing.T) {
			size := 200_000
			if peer == "antigravity" {
				size = 180 << 10 // the most agy sends whole
			}
			box := newLongPromptBox(t, peer, peer)
			for _, mode := range []string{"--fresh", "--continue"} {
				question := longQuestion(size)
				out, code := box.ask("long", mode, question)
				if code != 0 || !strings.Contains(out, "PEER_REPLY") {
					t.Fatalf("%s = exit %d:\n%s", mode, code, truncateForTest(out))
				}
				if mode == "--continue" && !strings.Contains(out, "resuming on "+peer) {
					t.Fatalf("the follow-up did not resume:\n%s", truncateForTest(out))
				}
				box.requireStartable()
				if got, _ := box.prompt(peer); got != question {
					t.Fatalf("%s: the peer got %d of %d bytes", mode, len(got), len(question))
				}
			}
		})
	}
}

func TestConsultContinueFallbackStartsWithALongTranscript(t *testing.T) {
	box := newLongPromptBox(t, "claude codex", "claude codex")
	first := longQuestion(120_000)
	if out, code := box.ask("long", "--fresh", first); code != 0 {
		t.Fatalf("first consult = exit %d:\n%s", code, truncateForTest(out))
	}
	if err := os.WriteFile(filepath.Join(box.dir, "claude.limited"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	second := longQuestion(20_000)
	out, code := box.ask("long", "--continue", second)
	if code != 0 || !strings.Contains(out, "trying fallback 2/2") {
		t.Fatalf("fallback = exit %d:\n%s", code, truncateForTest(out))
	}
	box.requireStartable()
	got, _ := box.prompt("codex")
	if !strings.Contains(got, first) || !strings.Contains(got, "PEER_REPLY") || !strings.HasSuffix(got, second) {
		t.Fatalf("the fallback did not get the whole transcript and follow-up: %d bytes", len(got))
	}
}

// The argument form is the one proven with real models, so every prompt that fits it keeps it.
func TestConsultPromptThatFitsStaysAnArgument(t *testing.T) {
	for _, peer := range allAgents {
		t.Run(peer, func(t *testing.T) {
			box := newLongPromptBox(t, peer, peer)
			for _, size := range []int{linuxArgumentLimitBytes - 1, linuxArgumentLimitBytes} {
				for _, mode := range []string{"--fresh", "--continue"} {
					question := longQuestion(size)
					if out, code := box.ask("long", mode, question); code != 0 {
						t.Fatalf("%s = exit %d:\n%s", mode, code, truncateForTest(out))
					}
					file, argument := box.prompt(peer)
					if size < linuxArgumentLimitBytes && (argument != question || file != "") {
						t.Errorf("%s of %d bytes: %d in the last argument, %d in a file", mode, size, len(argument), len(file))
					}
					if size >= linuxArgumentLimitBytes && file != question {
						t.Errorf("%s of %d bytes: %d in a file", mode, size, len(file))
					}
				}
			}
			box.requireStartable()
		})
	}
}

// agy cuts a longer prompt without an error, so the peer would answer without its end.
func TestConsultDoesNotSendAgyAPromptItCuts(t *testing.T) {
	const refusal = "the prompt is 184321 bytes and antigravity takes at most 184320"
	question := longQuestion(180<<10 + 1)
	t.Run("alone", func(t *testing.T) {
		box := newLongPromptBox(t, "antigravity", "antigravity")
		for _, step := range []struct{ mode, question, want string }{
			{"--fresh", question, refusal},
			{"--fresh", "short", "PEER_REPLY"},
			{"--continue", question, refusal},
			// The refused follow-up cost nothing: the session still resumes.
			{"--continue", "short again", "resuming on antigravity"},
		} {
			out, code := box.ask("long", step.mode, step.question)
			file, argument := box.prompt("antigravity")
			wantCode, wantArgument := 0, step.question
			if step.want == refusal {
				wantCode, wantArgument = 2, ""
			}
			if code != wantCode || !strings.Contains(out, step.want) || file != "" || argument != wantArgument {
				t.Fatalf("%s of %d bytes = exit %d:\n%s", step.mode, len(step.question), code, truncateForTest(out))
			}
		}
	})
	t.Run("fallback", func(t *testing.T) {
		box := newLongPromptBox(t, "antigravity claude", "antigravity claude")
		out, code := box.ask("long", "--fresh", question)
		_, agy := box.prompt("antigravity")
		claude, _ := box.prompt("claude")
		if code != 0 || !strings.Contains(out, refusal+" — trying fallback 2/2") || agy != "" || claude != question {
			t.Fatalf("consult = exit %d:\n%s", code, truncateForTest(out))
		}
	})
}
