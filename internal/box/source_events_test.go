package box

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSourceEvents(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	for _, dir := range []string{host, work} {
		w := sourceWatch{edits: e, events: newSourceEvents(), pending: map[string]bool{}, last: e.first}
		if w.events == nil {
			t.Fatal("no event watcher")
		}
		defer w.disarm()
		if err := w.scan(t.Context()); err != nil {
			t.Fatal(err)
		}
		if w.events == nil || w.wake() {
			t.Fatal("did not enter idle state")
		}
		f := filepath.Join(dir, "src", "event")
		if err := os.WriteFile(f, []byte("write"), 0600); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(time.Second); !w.wake(); {
			if time.Now().After(deadline) {
				t.Fatal("missing event for nested file")
			}
			time.Sleep(time.Millisecond)
		}
		w.disarm()
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	w := sourceWatch{edits: e, events: newSourceEvents()}
	if w.events == nil {
		t.Fatal("no event watcher")
	}
	defer w.disarm()
	e.service = &serviceSources{}
	putHostFile(t, stage, "refresh", "request", 0600)
	if !w.wake() {
		t.Fatal("service refresh did not wake idle sync")
	}
}

func TestSourceEventsInPlaceAndFinalSave(t *testing.T) {
	for _, test := range []struct {
		name           string
		events, editor bool
	}{
		{"armed", true, false}, {"fallback", false, false},
		{"editor armed", true, true}, {"editor fallback", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			host, work, stage, _ := sourcePair(t)
			e := seedSourcePair(t, host, work, stage)
			e.editor = test.editor
			started := make(chan struct{}, 1)
			stop, err := e.watchChanges(t.Context(), nil, func() *sourceEvents {
				select {
				case started <- struct{}{}:
				default:
				}
				if test.events {
					return newSourceEvents()
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if stop != nil {
					_ = stop()
				}
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("never armed idle watcher")
			}
			// Exercise both in-place writes and a rename, in opposite directions.
			for i, from := range []string{host, work} {
				to := work
				name, body := "source", "fresh"
				if i == 1 {
					to = host
					name = "src/gone"
					body = "second"
					putHostFile(t, from, "new", body, 0644)
					if err := os.Rename(filepath.Join(from, "new"), filepath.Join(from, name)); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(filepath.Join(from, name), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
				for deadline := time.Now().Add(8 * time.Second); ; {
					if data, err := os.ReadFile(filepath.Join(to, name)); err == nil && string(data) == body {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("save was not exchanged", name)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			putHostFile(t, host, "source", "last", 0644)
			err = stop()
			stop = nil
			if err != nil {
				t.Fatal(err)
			}
			assertSource(t, work, "source", "last")
		})
	}
}

func TestEditorReplyWake(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	e.editor = true
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	e.conflicts = map[string]bool{}
	scan := func() {
		t.Helper()
		if err := w.scan(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	putHostFile(t, host, "source", "first", 0644)
	scan()
	assertSource(t, work, "source", "first")
	if w.recent != "source" || w.until.IsZero() {
		t.Fatal("reply window not armed")
	}
	w.until = time.Now().Add(time.Hour)
	// Directory watch unavailable. A quiet follow-up must not drop the
	// short reply window or turn the editor's own write into a wakeup.
	scan()
	if w.wake() || w.wait(time.Now().Add(time.Hour)) > 20*time.Millisecond {
		t.Fatal("expected a quiet, armed reply check")
	}
	for i, from := range []string{work, host} {
		value := []string{"other", "again"}[i]
		putHostFile(t, from, "source", value, 0644)
		if !w.wake() {
			t.Fatal("probe missed a same-size edit")
		}
		if !w.wake() {
			t.Fatal("probe consumed the edit before the scan")
		}
		scan()
		if w.until.IsZero() {
			t.Fatal("reply window not renewed")
		}
		w.until = time.Now().Add(time.Hour)
		assertSource(t, host, "source", value)
		assertSource(t, work, "source", value)
	}
	w.until = time.Time{}
	putHostFile(t, host, "source", "after", 0644)
	if w.wake() || w.wait(time.Now().Add(time.Hour)) < time.Minute {
		t.Fatal("kept polling a file after the reply window expired")
	}
	scan()
	assertSource(t, work, "source", "after")
}
