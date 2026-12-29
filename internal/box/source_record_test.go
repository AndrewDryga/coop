package box

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/safefile"
)

func recordFixture(tb testing.TB, files int) *sourceEdits {
	tb.Helper()
	stage, err := safefile.OpenRoot(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { stage.Close() })
	e := &sourceEdits{stage: stage}
	e.Common = make(map[string]sourceVersion, files)
	sum := strings.Repeat("a", 64)
	for i := range files {
		e.Common[fmt.Sprintf("packages/component-%d/src/internal/module/file-%d.ts", i/50, i)] = sourceVersion{sum, 0644}
	}
	e.Original = maps.Clone(e.Common)
	return e
}

// A session must be able to reopen every record it wrote, up to the number
// of files one working copy may hold.
func TestSourceRecordReopensLargeProjects(t *testing.T) {
	files := maxInventoryObjects / 2
	if testing.Short() {
		files = 10000
	}
	e := recordFixture(t, files)
	if err := e.save(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(e.stage.Name(), "common.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d files: %d MiB", files, info.Size()>>20)
	saved, err := readSaveRecord(e.stage.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(saved.Common, e.Common) || !maps.Equal(saved.Original, e.Original) {
		t.Fatal("the reopened record differs")
	}
}

func TestSourceRecordKeepsOriginals(t *testing.T) {
	e := recordFixture(t, 0)
	one, two := sourceVersion{"one", 0644}, sourceVersion{"two", 0755}
	e.Common = map[string]sourceVersion{"same": one, "edited": two, "new": two, "removed": {}, "gone": {}}
	e.Original = map[string]sourceVersion{"same": one, "edited": one, "removed": one, "only-original": two, "gone": {}}
	e.Received = map[string][]sourceVersion{"edited": {one, two}}
	if err := e.save(); err != nil {
		t.Fatal(err)
	}
	saved, err := readSaveRecord(e.stage.Name())
	if !reflect.DeepEqual(saved.Received, e.Received) {
		t.Fatalf("lost what the person sent: %v", saved.Received)
	}
	if err != nil || !maps.Equal(saved.Common, e.Common) || !maps.Equal(saved.Original, e.Original) {
		t.Fatalf("%v: %v", saved.Original, err)
	}
	// An earlier co:op reads the record as this type and refuses one with
	// no Original. A part of the list would look like files it never shared.
	body, err := os.ReadFile(filepath.Join(e.stage.Name(), "common.json"))
	if err != nil {
		t.Fatal(err)
	}
	var earlier saveRecord
	if err := json.Unmarshal(body, &earlier); err != nil || earlier.Original != nil {
		t.Fatalf("an earlier co:op would accept %v (%v)", earlier.Original, err)
	}
	compact := `{"Compact":true,"Added":["c"],"Common":{"a":{"Sum":"x","Mode":420},"b":{"Sum":"y","Mode":420},"c":{"Sum":"z","Mode":420}},"Original":{"b":{"Sum":"w","Mode":420}}}`
	putHostFile(t, e.stage.Name(), "common.json", compact, 0600)
	saved, err = readSaveRecord(e.stage.Name())
	if err != nil || !maps.Equal(saved.Original, map[string]sourceVersion{"a": {"x", 0644}, "b": {"w", 0644}}) {
		t.Fatalf("%v: %v", saved.Original, err)
	}
	putHostFile(t, e.stage.Name(), "common.json", `{"Version":3,"Common":{}}`, 0600)
	if _, err = readSaveRecord(e.stage.Name()); err == nil || !strings.Contains(err.Error(), "has version 3, and this co:op reads version 2") {
		t.Fatalf("read a later version: %v", err)
	}
	// A session from before this version lists every original.
	full := `{"Common":{"a":{"Sum":"x","Mode":420},"b":{"Sum":"y","Mode":420}},"Original":{"a":{"Sum":"x","Mode":420}}}`
	putHostFile(t, e.stage.Name(), "common.json", full, 0600)
	saved, err = readSaveRecord(e.stage.Name())
	if err != nil || len(saved.Common) != 2 || !maps.Equal(saved.Original, map[string]sourceVersion{"a": {"x", 0644}}) {
		t.Fatalf("%+v %v", saved, err)
	}
	putHostFile(t, e.stage.Name(), "common.json", `{"Common":{}}`, 0600)
	if saved, err = readSaveRecord(e.stage.Name()); err != nil || saved.Original != nil {
		t.Fatal("invented a missing publication baseline", err)
	}
}

func BenchmarkSourceRecordSave(b *testing.B) {
	e := recordFixture(b, 60000)
	for b.Loop() {
		if err := e.save(); err != nil {
			b.Fatal(err)
		}
	}
}
