package cli

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ui"
)

// upReviewProject is a project whose services attach an external Docker volume and bind a secret
// file: both of coop up's questions.
func upReviewProject(t *testing.T) (repo, compose string, body []byte) {
	t.Helper()
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo = t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	compose = filepath.Join(repo, ".agent", "compose.yml")
	body = []byte("services:\n  web:\n    image: nginx:1\n    volumes: [customer:/data, \"../tls.key:/tls.key:ro\"]\nvolumes:\n  customer:\n    external: true\n    name: customer-data\n")
	if err := os.WriteFile(compose, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return repo, compose, body
}

func upApp(repo string, shim composeShim, t *testing.T) *app {
	return &app{cfg: &config.Config{RepoOverride: repo}, rt: shim.build(t), rtSet: true}
}

// upReview runs coop up --json and reads its document.
func upReview(t *testing.T, a *app) upReviewJSON {
	t.Helper()
	initInput = nil
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdUp([]string{"--json"}) })
	if code != 0 || err != nil {
		t.Fatalf("coop up --json = %d, %v:\n%s", code, err, out)
	}
	var doc upReviewJSON
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("coop up --json printed no document: %v\n%s", err, out)
	}
	return doc
}

// upStart runs a reviewed start with no terminal, as a program runs it.
func upStart(t *testing.T, a *app, args ...string) (int, string) {
	t.Helper()
	initInput = nil
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp(args) })
	return code, out
}

func TestUpJSONReviewsTheVolumesAndSecretFilesAndStartsNothing(t *testing.T) {
	repo, compose, body := upReviewProject(t)
	doc := upReview(t, upApp(repo, composeShim{services: []string{"web"}}, t))
	real, _ := filepath.EvalSymlinks(repo)
	if doc.Version != upDocumentVersion || doc.Project != real || doc.Compose != filepath.Join(".agent", "compose.yml") || !validApproveDigest(doc.Digest) {
		t.Fatalf("document = %+v", doc)
	}
	if !doc.AskVolumes || len(doc.Volumes) != 1 || doc.Volumes[0].Name != "customer-data" || !doc.Volumes[0].Writable ||
		!slices.Equal(doc.Volumes[0].UsedBy, []string{"web → /data"}) || doc.Volumes[0].Mountpoint == "" || doc.VolumeKind != "external" {
		t.Fatalf("volumes = %+v (ask %v, kind %q)", doc.Volumes, doc.AskVolumes, doc.VolumeKind)
	}
	if doc.Daemon == nil || doc.Daemon.ID != "fixture-daemon" {
		t.Fatalf("daemon = %+v", doc.Daemon)
	}
	if len(doc.SecretFiles) != 1 || doc.SecretFiles[0].Path != "tls.key" || len(doc.Images) != 1 || doc.Images[0].Service != "web" {
		t.Fatalf("secret files = %+v, images = %+v", doc.SecretFiles, doc.Images)
	}
	if _, ok := box.ApprovedServiceSecrets(repo, compose, body); ok {
		t.Fatal("coop up --json saved an approval")
	}
}

func TestUpDigestStartsTheReviewWithoutATerminal(t *testing.T) {
	repo, compose, body := upReviewProject(t)
	a := upApp(repo, composeShim{services: []string{"web"}}, t)
	doc := upReview(t, a)
	code, out := upStart(t, a, "--digest", doc.Digest, "--yes")
	if code != 0 || !strings.Contains(out, "[Compose output]") || !strings.Contains(out, "Docker-volume access approved") ||
		!strings.Contains(out, "Secret files stay hidden from services") || strings.Contains(out, "[y/N]") {
		t.Fatalf("reviewed start = %d:\n%s", code, out)
	}
	approval, ok := box.ApprovedServiceSecrets(repo, compose, body)
	if !ok || len(approval.Volumes) != 1 || len(approval.Paths) != 0 {
		t.Fatalf("saved approval = %+v, %v; want the volume and no secret file", approval, ok)
	}
	// The volume is approved now, so the next review asks nothing about it, yet a start without a
	// terminal still needs a review's digest.
	if code, out := upStart(t, a); code != 1 || strings.Contains(out, "[Compose output]") ||
		!strings.Contains(out, "start only from a terminal or with coop up --digest, even after approval.") {
		t.Fatalf("start with neither a terminal nor a digest = %d:\n%s", code, out)
	}
	// coop up --serve's refusal names its own reviewed form.
	root, p, err := loadProject(repo)
	if err != nil {
		t.Fatal(err)
	}
	var serveCode int
	serveOut := captureTerminal(t, func() { serveCode, _ = a.upServices(root, p, true, nil) })
	if serveCode != 1 || !strings.Contains(serveOut, "start only from a terminal or with coop up --serve --digest, even after approval.") {
		t.Fatalf("serve start with no terminal = %d:\n%s", serveCode, serveOut)
	}
	again := upReview(t, a)
	if again.AskVolumes || again.Digest == doc.Digest {
		t.Fatalf("review after the approval asks volumes %v, same digest %v", again.AskVolumes, again.Digest == doc.Digest)
	}
	if code, out := upStart(t, a, "--digest", again.Digest, "--yes", "--allow-secret-files"); code != 0 || !strings.Contains(out, "Secret-file access approved") {
		t.Fatalf("reviewed start with the secret files = %d:\n%s", code, out)
	}
	if approval, ok := box.ApprovedServiceSecrets(repo, compose, body); !ok || !slices.Equal(approval.Paths, []string{"tls.key"}) {
		t.Fatalf("saved approval = %+v, %v; want tls.key", approval, ok)
	}
}

func TestUpDigestRefusesAReviewThatChanged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, compose string) composeShim
	}{
		{"the Compose file", func(t *testing.T, compose string) composeShim {
			data, _ := os.ReadFile(compose)
			if err := os.WriteFile(compose, append(data, "# edited\n"...), 0o600); err != nil {
				t.Fatal(err)
			}
			return composeShim{services: []string{"web"}}
		}},
		{"the service image", func(t *testing.T, _ string) composeShim {
			t.Setenv("COOP_TEST_IMAGE_ID", "sha256:"+strings.Repeat("c", 64))
			return composeShim{services: []string{"web"}}
		}},
		{"a volume recreated under its name", func(*testing.T, string) composeShim {
			return composeShim{services: []string{"web"}, arms: `  *"volume inspect"*) printf '{"Name":"customer-data","Driver":"local","Scope":"local","Mountpoint":"/var/lib/docker/volumes/customer-data/_data","CreatedAt":"2026-12-14T00:00:00Z","Options":{}}\n' ;;` + "\n"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, compose, _ := upReviewProject(t)
			doc := upReview(t, upApp(repo, composeShim{services: []string{"web"}}, t))
			shim := tc.change(t, compose)
			code, out := upStart(t, upApp(repo, shim, t), "--digest", doc.Digest, "--yes", "--allow-secret-files")
			if code != 1 || strings.Contains(out, "[Compose output]") || !strings.Contains(out, "The services review changed since it was shown") ||
				!strings.Contains(out, "coop up --json") {
				t.Fatalf("start after %s changed = %d:\n%s", tc.name, code, out)
			}
			data, _ := os.ReadFile(compose)
			if _, ok := box.ApprovedServiceSecrets(repo, compose, data); ok {
				t.Fatal("a refused start saved an approval")
			}
		})
	}
}

// After a service image changes, declining the secret files stops the start and keeps the previous
// approval, as it does at a terminal.
func TestUpDigestRenewalWithoutTheSecretFilesKeepsThePreviousApproval(t *testing.T) {
	repo, compose, body := upReviewProject(t)
	a := upApp(repo, composeShim{services: []string{"web"}}, t)
	if code, out := upStart(t, a, "--digest", upReview(t, a).Digest, "--yes", "--allow-secret-files"); code != 0 {
		t.Fatalf("first reviewed start = %d:\n%s", code, out)
	}
	before, _ := box.ApprovedServiceSecrets(repo, compose, body)
	t.Setenv("COOP_TEST_IMAGE_ID", "sha256:"+strings.Repeat("b", 64))
	doc := upReview(t, a)
	if !doc.Renewal || len(doc.Images) != 1 || doc.Images[0].Previous != "sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("renewal review = %+v", doc)
	}
	code, out := upStart(t, a, "--digest", doc.Digest, "--yes")
	if code != 1 || strings.Contains(out, "[Compose output]") || !strings.Contains(out, "previous approval is unchanged") {
		t.Fatalf("renewal without the secret files = %d:\n%s", code, out)
	}
	if after, _ := box.ApprovedServiceSecrets(repo, compose, body); !slices.Equal(after.Paths, before.Paths) || after.Images["web"] != before.Images["web"] {
		t.Fatalf("declined renewal changed the approval:\nbefore=%+v\nafter=%+v", before, after)
	}
}

func TestUpDigestRefusesSecretFilesTheReviewDoesNotAskAbout(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte("services:\n  web:\n    image: nginx:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := upApp(repo, composeShim{services: []string{"web"}}, t)
	doc := upReview(t, a)
	if doc.AskVolumes || len(doc.Volumes) != 0 || len(doc.SecretFiles) != 0 || doc.Daemon != nil {
		t.Fatalf("review of plain services = %+v", doc)
	}
	if code, out := upStart(t, a, "--digest", doc.Digest, "--yes", "--allow-secret-files"); code != 1 || !strings.Contains(out, "asks about no secret files") ||
		strings.Contains(out, "[Compose output]") {
		t.Fatalf("--allow-secret-files with none = %d:\n%s", code, out)
	}
	if code, out := upStart(t, a, "--digest", doc.Digest, "--yes"); code != 0 || !strings.Contains(out, "Services ready") {
		t.Fatalf("reviewed start of plain services = %d:\n%s", code, out)
	}
}

// The digest covers each value a person is shown and a start depends on.
func TestUpReviewDigestCoversEveryField(t *testing.T) {
	base := upReviewJSON{Version: 1, Project: "/p", Compose: ".agent/compose.yml", ComposeSHA256: "c1",
		Daemon:     &upDaemonJSON{ID: "d1", Endpoint: "unix:///docker.sock"},
		Volumes:    []upVolumeJSON{{Name: "v", Writable: false, UsedBy: []string{"db → /data"}, Mountpoint: "/m", Created: "t1"}},
		VolumeKind: "external", AskVolumes: true,
		Images:      []upImageJSON{{Service: "db", Image: "postgres:18", ID: "sha256:a"}},
		SecretFiles: []upSecretFileJSON{{Path: "tls.key", Requested: true}},
		Hidden:      []upHiddenFileJSON{{Path: "dir", Reason: "a directory"}},
		UsesSHA256:  "u1", RestartUses: []string{"api"}, StartUses: []upStartUseJSON{{Name: "api", Path: "/api", Ports: []int{20001}}},
		Serve: &upServeJSON{Command: "npm run dev", Egress: "open", Services: true}}
	digest := upReviewDigest(base)
	for name, change := range map[string]func(d *upReviewJSON){
		"project":       func(d *upReviewJSON) { d.Project = "/q" },
		"compose bytes": func(d *upReviewJSON) { d.ComposeSHA256 = "c2" },
		"daemon":        func(d *upReviewJSON) { d.Daemon = &upDaemonJSON{ID: "d2", Endpoint: "unix:///docker.sock"} },
		"volume access": func(d *upReviewJSON) {
			d.Volumes = []upVolumeJSON{{Name: "v", Writable: true, UsedBy: []string{"db → /data"}, Mountpoint: "/m", Created: "t1"}}
		},
		"volume made": func(d *upReviewJSON) {
			d.Volumes = []upVolumeJSON{{Name: "v", UsedBy: []string{"db → /data"}, Mountpoint: "/m", Created: "t2"}}
		},
		"asked":       func(d *upReviewJSON) { d.AskVolumes = false },
		"image":       func(d *upReviewJSON) { d.Images = []upImageJSON{{Service: "db", Image: "postgres:18", ID: "sha256:b"}} },
		"secret file": func(d *upReviewJSON) { d.SecretFiles = []upSecretFileJSON{{Path: "other.key", Requested: true}} },
		"hidden file": func(d *upReviewJSON) { d.Hidden = nil },
		"renewal":     func(d *upReviewJSON) { d.Renewal = true },
		"uses":        func(d *upReviewJSON) { d.UsesSHA256 = "u2" },
		"restart":     func(d *upReviewJSON) { d.RestartUses = []string{"api", "auth"} },
		"plain start": func(d *upReviewJSON) { d.Serve = nil },
		"command":     func(d *upReviewJSON) { d.Serve = &upServeJSON{Command: "npm start", Egress: "open", Services: true} },
		"watch": func(d *upReviewJSON) {
			d.Serve = &upServeJSON{Command: "npm run dev", Watch: true, Egress: "open", Services: true}
		},
		"networking": func(d *upReviewJSON) { d.Serve = &upServeJSON{Command: "npm run dev", Egress: "filtered"} },
	} {
		changed := base
		change(&changed)
		if upReviewDigest(changed) == digest {
			t.Errorf("the digest does not cover the %s", name)
		}
	}
	shown := base
	shown.Digest = digest
	if upReviewDigest(shown) != digest {
		t.Error("the digest covers itself")
	}
	// uses_sha256 binds the dependencies; whether one still has to start is the start's to see.
	running := base
	running.StartUses = nil
	if upReviewDigest(running) != digest {
		t.Error("the digest covers start_uses")
	}
}

// JSON carries every serve.command that is not valid UTF-8 as the same U+FFFD text, so no digest
// could tell two of them apart: such a review needs a terminal, and its digest starts nothing.
func TestUpReviewOfAServeCommandThatIsNotUTF8NeedsATerminal(t *testing.T) {
	scope := func(command string) upReviewScope {
		return upReviewScope{serve: &upServeJSON{Command: command, Egress: "offline"}}
	}
	if doc := upScopeDocument("/p", scope("npm run dev")); doc.NeedsTerminal != "" {
		t.Fatalf("a valid command needs a terminal: %q", doc.NeedsTerminal)
	}
	for _, command := range []string{"dev \xff", "dev \xfe"} {
		doc := upScopeDocument("/p", scope(command))
		if !strings.Contains(doc.NeedsTerminal, "serve.command is not valid UTF-8") {
			t.Fatalf("review of %q needs no terminal: %+v", command, doc)
		}
		var err error
		out := captureTerminal(t, func() { err = upAnswerable(doc, &upAnswers{digest: doc.Digest, scope: scope(command)}) })
		if err == nil || !strings.Contains(out, "Run coop up --serve at a terminal.") {
			t.Fatalf("reviewed start of %q = %v:\n%s", command, err, out)
		}
	}
	// A Compose review that already needs a terminal keeps its reason and adds the command's.
	doc := upReviewJSON{NeedsTerminal: "The path \"\\xff\" is not valid UTF-8, so JSON cannot carry it exactly."}
	scope("dev \xff").fill(&doc, ui.SafeInline)
	if !strings.HasPrefix(doc.NeedsTerminal, "The path") || !strings.HasSuffix(doc.NeedsTerminal, "serve.command is not valid UTF-8, so JSON cannot carry it exactly.") {
		t.Fatalf("needs_terminal = %q", doc.NeedsTerminal)
	}
}

// A dependency's checkout is data: the review shows it escaped.
func TestUpReviewShowsAStartedUseAsData(t *testing.T) {
	scope := upReviewScope{usesSHA256: "u1", startUses: []upStartUseJSON{{Name: "api", Path: "/src/api\x1b[2J", Ports: []int{20001}}}}
	doc := upScopeDocument("/p", scope)
	if len(doc.StartUses) != 1 || doc.StartUses[0].Path != ui.SafeInline("/src/api\x1b[2J") || strings.Contains(doc.StartUses[0].Path, "\x1b") {
		t.Fatalf("review = %+v", doc)
	}
}

func TestUpReviewOptionsNeedTheirPair(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--json", "--yes"}, `Cannot combine "--json" and "--yes"`},
		{[]string{"--json", "--digest", digest, "--yes"}, `Cannot combine "--json" and "--digest"`},
		{[]string{"--digest", digest}, "--yes"},
		{[]string{"--yes"}, "--digest"},
		{[]string{"--allow-secret-files"}, "--digest"},
		{[]string{"--restart-uses"}, `"--restart-uses" needs "--digest"`},
		{[]string{"--yes", "--restart-uses"}, `"--yes" needs "--digest"`},
		{[]string{"--digest", digest, "--restart-uses"}, `"--digest" needs "--yes"`},
		{[]string{"--json", "--restart-uses"}, `Cannot combine "--json" and "--restart-uses"`},
		{[]string{"--serve", "--restart-uses"}, `"--restart-uses" needs "--digest"`},
		{[]string{"--serve", "--digest", digest, "--restart-uses"}, `"--digest" needs "--yes"`},
		{[]string{"--serve", "--json", "--restart-uses"}, `Cannot combine "--json" and "--restart-uses"`},
		{[]string{"--serve", "--yes"}, "--digest"},
		{[]string{"--serve", "--watch", "--allow-secret-files"}, "--digest"},
		{[]string{"--serve", "--digest", digest}, "--yes"},
		{[]string{"--serve", "--json", "--yes"}, `Cannot combine "--json" and "--yes"`},
		{[]string{"--serve", "--watch", "--json", "--digest", digest, "--yes"}, `Cannot combine "--json" and "--digest"`},
		{[]string{"--digest", "ABC", "--yes"}, "64 lowercase hexadecimal characters"},
		{[]string{"--digest", digest, "--digest", digest, "--yes"}, "--digest"},
	} {
		code, err := (&app{cfg: &config.Config{}}).cmdUp(tc.args)
		if code != 2 || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("coop up %v = %d, %v; want a usage refusal naming %q", tc.args, code, err, tc.want)
		}
	}
}

// The usage line coop up prints for an argument it has no place for, and the synopsis of its help
// page, name every option it accepts.
func TestUpUsageNamesEveryOption(t *testing.T) {
	_, err := (&app{cfg: &config.Config{}}).cmdUp([]string{"extra"})
	if err == nil || !strings.Contains(err.Error(), "Usage: "+upSyntax) {
		t.Fatalf("coop up extra = %v; want the usage line %q", err, upSyntax)
	}
	checkUsageNamesEveryOption(t, "up", upSyntax, upOptions)
}

// The person must see that it is a folder co:op cannot list, and who gets it.
func TestUpAsksAboutTheUnreadableFolderAServiceNames(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read permission-restricted folders")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	repo, compose, _ := upReviewProject(t)
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for name, body := range map[string]string{".gitignore": "pgdata/\n", ".agent/compose.yml": "services:\n  db:\n    image: postgres:18\n    volumes: [\"../pgdata:/data\"]\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data := filepath.Join(repo, "pgdata")
	if err := os.Mkdir(data, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(data, 0700) })
	a := upApp(repo, composeShim{services: []string{"db"}}, t)
	doc := upReview(t, a)
	if len(doc.SecretFiles) != 1 || doc.SecretFiles[0].Path != "pgdata" || !slices.Equal(doc.SecretFiles[0].Folder, []upFolderUseJSON{{"db", true}}) {
		t.Fatalf("secret files = %+v", doc.SecretFiles)
	}
	review, err := box.ReviewServiceStart(repo, compose, a.rt, true)
	if err != nil {
		t.Fatal(err)
	}
	var yes bool
	said := captureTerminal(t, func() {
		yes = askSecretsAtTerminal(review.Secrets, ".agent/compose.yml", bufio.NewScanner(strings.NewReader("y\n")))
	})
	if !yes {
		t.Error("a yes was not taken")
	}
	for _, want := range []string{"ask to use 1 folder co:op cannot read.", "pgdata", "Service db gets it read/write.", "co:op does not hide secret files in it.", "These folders stay hidden", "use these folders?"} {
		if !strings.Contains(said, want) {
			t.Errorf("no %q in:\n%s", want, said)
		}
	}
	if strings.Contains(said, "1 secret file") || strings.Contains(said, "these files") || strings.Contains(said, "project.yaml") {
		t.Errorf("called the folder a file:\n%s", said)
	}
	if err := review.Secrets.Approve(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // the disk can give the next folder the same number
	if err := os.Mkdir(data, 0); err != nil {
		t.Fatal(err)
	}
	if doc = upReview(t, a); len(doc.SecretFiles) != 1 || !doc.SecretFiles[0].Changed {
		t.Errorf("another folder: %+v", doc.SecretFiles)
	}
	if review, err = box.ReviewServiceStart(repo, compose, a.rt, true); err != nil {
		t.Fatal(err)
	}
	said = captureTerminal(t, func() {
		askSecretsAtTerminal(review.Secrets, ".agent/compose.yml", bufio.NewScanner(strings.NewReader("n\n")))
	})
	if !strings.Contains(said, "You approved another folder with this name.") {
		t.Errorf("does not say that the folder changed:\n%s", said)
	}
}
