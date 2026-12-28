package acpctl

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/acpproxy"
	"github.com/AndrewDryga/coop/internal/config"
)

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

type countLines struct {
	left int
	done func()
}

func (w *countLines) Write(p []byte) (int, error) {
	if w.left -= bytes.Count(p, []byte{'\n'}); w.left == 0 {
		w.done()
	}
	return len(p), nil
}

// BenchmarkBoxLineToEditor is what one line of a turn costs between the box and the editor: the whole
// proxy and controller, as the editor session runs them.
func BenchmarkBoxLineToEditor(b *testing.B) {
	update := func(body string) string {
		return `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":` + body + "}}\n"
	}
	tool := func(line string, size int) string {
		return update(`{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed","content":[{"type":"content","content":{"type":"text","text":"` + strings.Repeat(line, size/len(line)) + `"}}]}`)
	}
	for _, bc := range []struct{ name, line string }{
		{"chunk", update(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":" the next few words"}}`)},
		{"tool-1MB", tool(`ok  package/name 0.123s\n`, 1<<20)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			dir := b.TempDir()
			c := New(&config.Config{ConfigDir: dir}, "claude", "", "", dir, Selection{}, nil, nil,
				withTestAccounts(testHost(), map[string][]string{"claude": {"personal", "work"}}))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			editorIn, _ := io.Pipe()
			boxOut, box := io.Pipe()
			factory := func(context.Context) (*acpproxy.Child, error) {
				return &acpproxy.Child{In: nopWriteCloser{io.Discard}, Out: boxOut, Stop: func() { _ = box.Close() }, Provider: "claude"}, nil
			}
			go func() {
				for range b.N {
					if _, err := io.WriteString(box, bc.line); err != nil {
						return
					}
				}
			}()
			b.SetBytes(int64(len(bc.line)))
			b.ReportAllocs()
			b.ResetTimer()
			_ = acpproxy.RunWith(ctx, editorIn, &countLines{b.N, cancel}, factory, c.Hooks(), acpproxy.RunOpts{NoEditorHostAccess: true})
		})
	}
}
