package box

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func snapshotVolumes(t *testing.T, data []byte) (volumes []any, declared map[string]any) {
	t.Helper()
	var doc struct {
		Services map[string]struct {
			Volumes []any `yaml:"volumes"`
		} `yaml:"services"`
		Volumes map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Services["db"].Volumes, doc.Volumes
}

func workspaceMount(rel string, readOnly bool, target string) map[string]any {
	options := map[string]any{"nocopy": true}
	if rel != "" {
		options["subpath"] = rel
	}
	return map[string]any{"type": "volume", "source": serviceWorkspaceVolume, "target": target, "read_only": readOnly, "volume": options}
}

// Every bind of a start reaches its folder as a subpath of the workspace volume, worked out from how the
// source is spelled, never by following a link: folders and files, a link (Docker follows it under the
// workspace at each start), the workspace itself, short and long form, read-only kept, and a workspace
// path with a "$" in it kept literal.
func TestComposeSnapshotMountsRepositoryBindsAsWorkspaceSubpaths(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "a$b")
	repo := filepath.Join(parent, "repo")
	file := filepath.Join(repo, ".agent", "compose.yml")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("init.sql", filepath.Join(repo, "alias.sql")); err != nil {
		t.Fatal(err)
	}
	body := `services:
  db:
    image: postgres:18
    volumes:
      - ../data:/data
      - ../init.sql:/init.sql:ro,cached
      - ../alias.sql:/alias.sql:ro
      - ..:/repo:ro
      - ` + root + `/data:/absolute
      - pgdata:/var/lib/postgresql
      - /anonymous
      - type: bind
        source: ../data
        target: /long
        read_only: true
        bind: {create_host_path: false}
volumes:
  pgdata: {}
`
	data, err := composeSnapshot(repo, file, []byte(body), false)
	if err != nil {
		t.Fatal(err)
	}
	volumes, declared := snapshotVolumes(t, data)
	want := []any{
		workspaceMount("data", false, "/data"),
		workspaceMount("init.sql", true, "/init.sql"),
		workspaceMount("alias.sql", true, "/alias.sql"),
		workspaceMount("", true, "/repo"),
		workspaceMount("data", false, "/absolute"),
		"pgdata:/var/lib/postgresql",
		"/anonymous",
		workspaceMount("data", true, "/long"),
	}
	if !reflect.DeepEqual(volumes, want) {
		t.Fatalf("volumes:\n%#v\nwant\n%#v", volumes, want)
	}
	wantVolume := map[string]any{"driver": "local", "driver_opts": map[string]any{"type": "none", "o": "bind,rw", "device": strings.ReplaceAll(root, "$", "$$")}}
	if got := declared[serviceWorkspaceVolume]; !reflect.DeepEqual(got, wantVolume) {
		t.Fatalf("workspace volume = %#v, want %#v", got, wantVolume)
	}
	if _, ok := declared["pgdata"]; !ok {
		t.Fatal("the project's own volume went missing")
	}
}

// A folder swapped for a link out of the workspace after validation, before the snapshot, still mounts
// as its subpath, never as a bind of where the link leads: Docker refuses that subpath at start.
func TestComposeSnapshotReadsNoLinkSwappedInAfterValidation(t *testing.T) {
	repo, file := writeCompose(t, "services:\n  db:\n    image: postgres:18\n    volumes: [\"../data:/data\"]\n")
	if err := os.Mkdir(filepath.Join(repo, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := readValidatedCompose(file, repo, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "data")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(repo, "data")); err != nil {
		t.Fatal(err)
	}
	snapshot, err := composeSnapshot(repo, file, data, false)
	if err != nil {
		t.Fatal(err)
	}
	if volumes, _ := snapshotVolumes(t, snapshot); !reflect.DeepEqual(volumes, []any{workspaceMount("data", false, "/data")}) {
		t.Fatalf("volumes after the swap = %#v, want the folder's subpath", volumes)
	}
}

// A file with no bind gets no workspace volume and keeps its bytes; a source spelled outside the
// workspace, which validation refuses in a project's file, is refused here too and never becomes a bind.
func TestComposeSnapshotAddsTheWorkspaceVolumeOnlyWhenUsed(t *testing.T) {
	repo, file := writeCompose(t, "")
	plain := "services:\n  db:\n    image: postgres:18\n    volumes: [\"pgdata:/data\"]\nvolumes:\n  pgdata: {}\n"
	data, err := composeSnapshot(repo, file, []byte(plain), false)
	if err != nil || string(data) != plain {
		t.Fatalf("snapshot = %q, %v; want the file unchanged", data, err)
	}
	for _, source := range []string{t.TempDir(), "../..", "../../elsewhere"} {
		data, err = composeSnapshot(repo, file, []byte("services:\n  db:\n    image: postgres:18\n    volumes: [\""+source+":/x\"]\n"), false)
		if err == nil || !strings.Contains(err.Error(), "not spelled inside the workspace") {
			t.Fatalf("%s: snapshot = %q, %v; want a refusal", source, data, err)
		}
	}
}

// The workspace volume's name is Coop's: a project's file that declares it, by key or Docker name, or
// mounts it, is refused, since a service naming it would get the workspace with no file shadowed.
func TestValidateComposeRefusesTheWorkspaceVolumeName(t *testing.T) {
	for name, body := range map[string]string{
		"current":        "services:\n  x:\n    image: a\nvolumes:\n  v2_coop-workspace: {}\n",
		"private":        "services:\n  x:\n    image: a\n    volumes: [\"private_v2_coop-workspace:/repo\"]\n",
		"declared":       "services:\n  x:\n    image: a\nvolumes:\n  coop-workspace: {}\n",
		"named":          "services:\n  x:\n    image: a\nvolumes:\n  data:\n    name: coop-demo-12345678_coop-workspace\n",
		"mounted short":  "services:\n  x:\n    image: a\n    volumes: [\"coop-workspace:/repo\"]\n",
		"mounted long":   "services:\n  x:\n    image: a\n    volumes: [{type: volume, source: coop-workspace, target: /repo}]\n",
		"other project":  "services:\n  x:\n    image: a\n    volumes: [\"coop-other-87654321_coop-workspace:/repo\"]\n",
		"external named": "services:\n  x:\n    image: a\nvolumes:\n  data:\n    external: true\n    name: coop-workspace\n",
	} {
		t.Run(name, func(t *testing.T) {
			repo, file := writeCompose(t, body)
			if _, err := readValidatedCompose(file, repo, false); err == nil || !strings.Contains(err.Error(), "co:op's own") {
				t.Fatalf("err = %v; want the reserved name refused", err)
			}
		})
	}
	repo, file := writeCompose(t, "services:\n  x:\n    image: a\n    volumes: [\"workspace:/w\"]\nvolumes:\n  workspace: {}\n")
	if _, err := readValidatedCompose(file, repo, false); err != nil {
		t.Fatalf("an ordinary volume name was refused: %v", err)
	}
}

// A Docker that cannot mount a volume subpath refuses the start, naming the version it needs: falling
// back to plain binds would bring back the swap the subpath closes.
func TestServicesNeedDockerEngine26(t *testing.T) {
	for version, ok := range map[string]bool{"26.0.0": true, "29.8.2": true, "26": true, "25.0.5": false, "20.10.24": false, "": false, "nightly": false} {
		err := volumeSubpathSupport(version)
		if ok != (err == nil) || !ok && !strings.Contains(err.Error(), "Docker Engine 26 or later") {
			t.Errorf("%q: %v", version, err)
		}
	}
}

func TestServiceWorkspaceUpgrade(t *testing.T) {
	repo, file := writeCompose(t, "services:\n  db:\n    image: postgres\n    volumes: [../data:/data, ../sql:/sql:ro]\n")
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	view := &serviceView{serviceRelay: serviceRelay{Project: "demo"}, dir: t.TempDir()}
	private := view.volume()
	if private != "demo-"+view.key()[:32]+"_coop-workspace" {
		t.Fatal("changed the private volume observed by an active relay")
	}
	for name, want := range map[string]bool{
		"demo_coop-workspace": true, "demo_v2_coop-workspace": true, private: true,
		"demo_state": false, "demo_other_coop-workspace": false, "other_v2_coop-workspace": false,
	} {
		if workspaceVolume("demo", name) != want {
			t.Errorf("workspace volume classification for %q", name)
		}
	}
	for _, legacy := range []bool{false, true} {
		view.legacyVolume = legacy
		snapshot, err := composeSourceSnapshot(repo, file, body, false, view)
		if err != nil {
			t.Fatal(err)
		}
		volumes, declared := snapshotVolumes(t, snapshot)
		want := workspaceMount("data", false, "/data")
		want["source"] = "private_v2_coop-workspace"
		if !reflect.DeepEqual(volumes, []any{want, workspaceMount("sql", true, "/sql")}) {
			t.Fatalf("unexpected subpaths %v", volumes)
		}
		source := map[string]any{"name": private, "external": true}
		if !legacy {
			source = map[string]any{"name": private, "driver": "local", "driver_opts": map[string]any{
				"type": "none", "o": "bind,rw", "device": view.workspace(),
			}}
		}
		if !reflect.DeepEqual(declared[serviceSourceVolume], source) {
			t.Fatalf("legacy %v: got %v, want %v", legacy, declared[serviceSourceVolume], source)
		}
	}
}
