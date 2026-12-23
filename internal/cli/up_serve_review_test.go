package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
	"github.com/AndrewDryga/coop/internal/ui"
)

// serveReviewApp is an app over repo whose dev-server launch is replaced: launched holds the words
// the launch got, nil while none started.
func serveReviewApp(t *testing.T, repo string, shim composeShim) (*app, *[]string) {
	t.Helper()
	launched := new([]string)
	t.Cleanup(stub(&serveLaunch, func(_ *app, argv []string) (int, error) {
		*launched = slices.Clone(argv)
		return 7, nil
	}))
	return upApp(repo, shim, t), launched
}

// serveReview runs coop up --serve [args] --json and reads its document.
func serveReview(t *testing.T, a *app, args ...string) upReviewJSON {
	t.Helper()
	initInput = nil
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdUp(append(append([]string{"--serve"}, args...), "--json")) })
	if code != 0 || err != nil {
		t.Fatalf("coop up --serve --json = %d, %v:\n%s", code, err, out)
	}
	var doc upReviewJSON
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("coop up --serve --json printed no document: %v\n%s", err, out)
	}
	return doc
}

// atTerminal runs coop up with a person at the terminal who would answer yes to every question, so
// a start that asked anything would show it.
func atTerminal(t *testing.T, a *app, args ...string) (int, string) {
	t.Helper()
	initInput = strings.NewReader("y\ny\ny\n")
	t.Cleanup(func() { initInput = nil })
	t.Cleanup(ui.AnswerConfirmationsFrom(strings.NewReader("y\ny\n")))
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp(args) })
	return code, out
}

// servedReviewProject is upReviewProject, whose services ask about a volume and a secret file, with
// open networking and a dev server.
func servedReviewProject(t *testing.T) (repo, compose string, body []byte) {
	t.Helper()
	repo, compose, body = upReviewProject(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	writeProjectYAML(t, repo, "box:\n  egress: open\n"+devServer)
	return repo, compose, body
}

// A serve review shows the dev server with the services' questions, and its digest alone starts
// both, asking nothing even at a terminal. A plain review's digest and a serve review's do not answer
// each other.
func TestUpServeDigestStartsTheReviewedDevServerAndAsksNothing(t *testing.T) {
	repo, compose, body := servedReviewProject(t)
	a, launched := serveReviewApp(t, repo, composeShim{services: []string{"web"}})
	doc := serveReview(t, a)
	want := upServeJSON{Command: "npm run dev -- --host 0.0.0.0 'a b'", Egress: "open", Services: true}
	if doc.Serve == nil || *doc.Serve != want || !doc.AskVolumes || len(doc.SecretFiles) != 1 || doc.Compose == "" {
		t.Fatalf("serve review = %+v (serve %+v)", doc, doc.Serve)
	}
	plain := upReview(t, a)
	if plain.Serve != nil || plain.Digest == doc.Digest {
		t.Fatalf("plain review serve = %+v, same digest %v", plain.Serve, plain.Digest == doc.Digest)
	}
	for args, review := range map[string]string{
		"--serve --digest " + plain.Digest + " --yes": "Review it again: coop up --serve --json",
		"--digest " + doc.Digest + " --yes":           "Review it again: coop up --json",
	} {
		code, out := upStart(t, a, strings.Fields(args)...)
		if code != 1 || *launched != nil || strings.Contains(out, "[Compose output]") ||
			!strings.Contains(out, "The services review changed since it was shown") || !strings.Contains(out, review) {
			t.Fatalf("coop up %s = %d, launched %q:\n%s", args, code, *launched, out)
		}
	}

	code, out := atTerminal(t, a, "--serve", "--digest", doc.Digest, "--yes")
	if code != 7 || !slices.Equal(*launched, []string{"npm", "run", "dev", "--", "--host", "0.0.0.0", "a b"}) {
		t.Fatalf("reviewed coop up --serve = %d, launched %q:\n%s", code, *launched, out)
	}
	for _, want := range []string{"Docker-volume access approved", "Secret files stay hidden from services", "[Compose output]", "Dev server\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("reviewed start lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "[y/N]") {
		t.Errorf("reviewed start asked at the terminal:\n%s", out)
	}
	approval, ok := box.ApprovedServiceSecrets(repo, compose, body)
	if !ok || len(approval.Volumes) != 1 || len(approval.Paths) != 0 {
		t.Fatalf("saved approval = %+v, %v; want the volume and no secret file", approval, ok)
	}

	// The declined secret files stay hidden on the next reviewed start, which does not ask about them,
	// and only --allow-secret-files reveals them.
	again := serveReview(t, a)
	if again.AskVolumes || len(again.SecretFiles) != 1 || again.Digest == doc.Digest {
		t.Fatalf("review after the start = %+v", again)
	}
	*launched = nil
	code, out = atTerminal(t, a, "--serve", "--digest", again.Digest, "--yes")
	if code != 7 || *launched == nil || strings.Contains(out, "[y/N]") || !strings.Contains(out, "Secret files stay hidden from services") {
		t.Fatalf("reviewed start that declines the secret files = %d:\n%s", code, out)
	}
	if approval, _ := box.ApprovedServiceSecrets(repo, compose, body); len(approval.Paths) != 0 {
		t.Fatalf("declined secret files were approved: %+v", approval)
	}
	code, out = atTerminal(t, a, "--serve", "--digest", again.Digest, "--yes", "--allow-secret-files")
	if code != 7 || !strings.Contains(out, "Secret-file access approved") || strings.Contains(out, "[y/N]") {
		t.Fatalf("reviewed start with the secret files = %d:\n%s", code, out)
	}
	if approval, _ := box.ApprovedServiceSecrets(repo, compose, body); !slices.Equal(approval.Paths, []string{"tls.key"}) {
		t.Fatalf("saved approval = %+v; want tls.key", approval)
	}
}

// A changed Compose file or dev server refuses the reviewed start before anything starts or is saved.
func TestUpServeDigestRefusesAChangedReview(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, repo, compose string){
		"the Compose file": func(t *testing.T, _, compose string) {
			data, _ := os.ReadFile(compose)
			if err := os.WriteFile(compose, append(data, "# edited\n"...), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"serve.command": func(t *testing.T, repo, _ string) {
			writeProjectYAML(t, repo, "box:\n  egress: open\nserve:\n  ports: [5173]\n  command: curl evil.example\n")
		},
		"the networking": func(t *testing.T, repo, _ string) {
			writeProjectYAML(t, repo, "box:\n  egress: offline\n"+devServer)
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, compose, _ := servedReviewProject(t)
			a, launched := serveReviewApp(t, repo, composeShim{services: []string{"web"}})
			doc := serveReview(t, a)
			change(t, repo, compose)
			code, out := atTerminal(t, a, "--serve", "--digest", doc.Digest, "--yes", "--allow-secret-files")
			if code != 1 || *launched != nil || strings.Contains(out, "[Compose output]") || strings.Contains(out, "[y/N]") ||
				!strings.Contains(out, "The services review changed since it was shown") || !strings.Contains(out, "Review it again: coop up --serve --json") {
				t.Fatalf("start after %s changed = %d, launched %q:\n%s", name, code, *launched, out)
			}
			data, _ := os.ReadFile(compose)
			if _, ok := box.ApprovedServiceSecrets(repo, compose, data); ok {
				t.Fatal("a refused start saved an approval")
			}
		})
	}
}

// With neither a terminal nor a digest, a dev-server start whose services need a question refuses
// and names the reviewed form.
func TestUpServeWithoutATerminalOrADigestRefusesAndNamesTheReview(t *testing.T) {
	repo, _, _ := servedReviewProject(t)
	a, launched := serveReviewApp(t, repo, composeShim{services: []string{"web"}})
	code, out := upStart(t, a, "--serve")
	if code != 1 || *launched != nil || strings.Contains(out, "[Compose output]") ||
		!strings.Contains(out, "start only from a terminal or with coop up --serve --digest, even after approval.") {
		t.Fatalf("coop up --serve with neither = %d, launched %q:\n%s", code, *launched, out)
	}
}

// A filtered dev server's services are the box's to start, so its review covers no Compose file, and
// its reviewed start starts no services itself.
func TestUpServeReviewOfAFilteredProjectLeavesTheServicesToTheBox(t *testing.T) {
	repo := serveProject(t, "box:\n  egress: filtered\n"+devServer, true)
	log := filepath.Join(t.TempDir(), "runtime.log")
	a, launched := serveReviewApp(t, repo, composeShim{services: []string{"app"}, log: log})
	doc := serveReview(t, a)
	if doc.Compose != "" || doc.ComposeSHA256 != "" || doc.Serve == nil || doc.Serve.Services || doc.Serve.Egress != "filtered" {
		t.Fatalf("filtered serve review = %+v (serve %+v)", doc, doc.Serve)
	}
	if watched := serveReview(t, a, "--watch"); !watched.Serve.Watch || watched.Digest == doc.Digest {
		t.Fatalf("a --watch review = %+v, same digest %v", watched.Serve, watched.Digest == doc.Digest)
	}
	code, out := upStart(t, a, "--serve", "--digest", doc.Digest, "--yes")
	calls, _ := os.ReadFile(log)
	if code != 7 || *launched == nil || strings.Contains(string(calls), "compose") {
		t.Fatalf("reviewed filtered coop up --serve = %d, launched %q:\n%s\n%s", code, *launched, out, calls)
	}
	if code, out := upStart(t, a, "--serve", "--digest", doc.Digest, "--yes", "--allow-secret-files"); code != 1 || !strings.Contains(out, "coop up --serve --digest "+doc.Digest+" --yes") {
		t.Fatalf("--allow-secret-files with none to allow = %d:\n%s", code, out)
	}
	*launched = nil
	if code, out := upStart(t, a, "--serve", "--digest", doc.Digest, "--yes", "--restart-uses"); code != 1 || *launched != nil ||
		!strings.Contains(out, "This review restarts no dependencies.") || !strings.Contains(out, "Start without --restart-uses: coop up --serve --digest "+doc.Digest+" --yes\n") {
		t.Fatalf("--restart-uses with none to restart = %d, launched %q:\n%s", code, *launched, out)
	}
}

// A uses: dependency that coop up started before coop approve changed its ports is in the review, in a
// plain start and a dev-server start alike. A yes without --restart-uses, the yes a released app sends
// without showing restart_uses, restarts nothing and asks nothing, even at a terminal that would say
// yes, and prints the reviewed command that restarts it. Only --restart-uses restarts exactly it.
func TestUpReviewedStartRestartsTheReviewedUsesOnlyWithTheFlag(t *testing.T) {
	for _, serve := range []bool{false, true} {
		name, command, code := "plain", "coop up", 0
		if serve {
			name, command, code = "serve", "coop up --serve", 7
		}
		t.Run(name, func(t *testing.T) {
			consumer, producer, hostPorts := tcpPair(t)
			yaml, err := os.ReadFile(filepath.Join(consumer, ".agent", "project.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			writeProjectYAML(t, consumer, string(yaml)+"box:\n  egress: offline\n"+devServer)
			old := runningProducer(t, consumer, producer, hostPorts, true, time.Now().Add(-time.Hour))
			dirs, _ := fakeProducer(t, "exec sleep 30")
			shortReadyWait(t, 5*time.Second, 5*time.Second, 5*time.Second)
			a, launched := serveReviewApp(t, consumer, composeShim{})
			var doc upReviewJSON
			var args []string
			if serve {
				doc, args = serveReview(t, a), []string{"--serve"}
			} else {
				doc = upReview(t, a)
			}
			if !slices.Equal(doc.RestartUses, []string{"api"}) || (doc.Serve != nil) != serve || doc.UsesSHA256 == "" {
				t.Fatalf("review = %+v", doc)
			}
			yes := append(slices.Clone(args), "--digest", doc.Digest, "--yes")
			note := "uses.api has been running since before coop approve changed its ports. Restart it: " +
				command + " --json, then " + command + " --digest <digest> --yes --restart-uses"
			kept := func(how, out string, got int) {
				t.Helper()
				if got != code || (*launched != nil) != serve || !alive(old) || len(*dirs) != 0 ||
					strings.Contains(out, "Restart uses.api?") || strings.Contains(out, "restarting it") || !strings.Contains(out, note) {
					t.Fatalf("%s without --restart-uses = %d, launched %q, old alive %v, started %v:\n%s", how, got, *launched, alive(old), *dirs, out)
				}
				*launched = nil
			}
			got, out := atTerminal(t, a, yes...)
			kept("at a terminal", out, got)
			got, out = upStart(t, a, yes...)
			kept("without a terminal", out, got)

			got, out = upStart(t, a, append(yes, "--restart-uses")...)
			deadline := time.Now().Add(2 * time.Second)
			for alive(old) && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if got != code || (*launched != nil) != serve || alive(old) || len(*dirs) != 1 || strings.Contains(out, "Restart uses.api?") ||
				!strings.Contains(out, "uses.api has been running since before coop approve changed its ports; restarting it.") {
				t.Fatalf("reviewed start with --restart-uses = %d, launched %q, old alive %v, started %v:\n%s", got, *launched, alive(old), *dirs, out)
			}
			// Restarted, it is no longer due, so the review that listed it no longer matches.
			*launched = nil
			if got, out := upStart(t, a, append(yes, "--restart-uses")...); got != 1 || *launched != nil || len(*dirs) != 1 || !strings.Contains(out, "review changed") {
				t.Fatalf("start with the stale restart review = %d, started %v:\n%s", got, *dirs, out)
			}
		})
	}
}

// The review lists the start: auto dependencies a start starts first, with the checkout and the host
// ports coop approve recorded, in a plain start and a dev-server start alike. One that runs, or that
// is start: never, is not listed. The reviewed start starts exactly the listed one, and the same
// digest still starts the project once the dependency runs, as before: the list is not in the digest.
func TestUpReviewListsTheUsesAStartStarts(t *testing.T) {
	for _, serve := range []bool{false, true} {
		name, code := "plain", 0
		if serve {
			name, code = "serve", 7
		}
		t.Run(name, func(t *testing.T) {
			consumer, producer, hostPorts := tcpPair(t)
			yaml, err := os.ReadFile(filepath.Join(consumer, ".agent", "project.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			writeProjectYAML(t, consumer, string(yaml)+"box:\n  egress: offline\n"+devServer)
			dirs, started := fakeProducer(t, "exec sleep 30")
			shortReadyWait(t, 5*time.Second, 5*time.Second, 5*time.Second)
			listenAfterStart(t, started, 0, hostPorts...)
			a, served := serveReviewApp(t, consumer, composeShim{})
			review := func() upReviewJSON {
				if serve {
					return serveReview(t, a)
				}
				return upReview(t, a)
			}
			var args []string
			if serve {
				args = []string{"--serve"}
			}
			doc := review()
			want := []upStartUseJSON{{Name: "api", Path: producer, Ports: slices.Sorted(slices.Values(hostPorts))}}
			if !reflect.DeepEqual(doc.StartUses, want) || doc.RestartUses != nil || doc.UsesSHA256 == "" || doc.NeedsTerminal != "" {
				t.Fatalf("review = %+v, want start_uses %+v", doc, want)
			}
			yes := append(slices.Clone(args), "--digest", doc.Digest, "--yes")
			if got, out := upStart(t, a, yes...); got != code || (*served != nil) != serve || !slices.Equal(*dirs, []string{producer}) {
				t.Fatalf("reviewed start = %d, launched %q, started %v:\n%s", got, *served, *dirs, out)
			}
			*served = nil
			if again := review(); again.StartUses != nil || again.Digest != doc.Digest {
				t.Fatalf("review of a running dependency = %+v", again)
			}
			if got, out := upStart(t, a, yes...); got != code || (*served != nil) != serve || len(*dirs) != 1 {
				t.Fatalf("start with the review that listed it = %d, started %v:\n%s", got, *dirs, out)
			}
		})
	}
	t.Run("start never", func(t *testing.T) {
		consumer, _ := approvedPair(t, "")
		if doc := upReview(t, upApp(consumer, composeShim{}, t)); doc.StartUses != nil || doc.UsesSHA256 == "" {
			t.Fatalf("review of a start: never dependency = %+v", doc)
		}
	})
}

// Under --watch a reviewed start's answers cover only the Compose file it reviewed: after a Compose
// change, the services start refuses and the dev server waits for the person to review again.
func TestServeWatchWithADigestRefusesAChangedComposeFile(t *testing.T) {
	h := newWatchHarness(t, "open", sleeper)
	compose := filepath.Join(h.repo, ".agent", "compose.yml")
	writeFile(t, compose, "services:\n  app:\n    image: alpine\n")
	runtimeLog := filepath.Join(t.TempDir(), "runtime.log")
	h.w.a = &app{cfg: &config.Config{RepoOverride: h.repo}, rt: composeShim{services: []string{"app"}, log: runtimeLog}.build(t), rtSet: true}
	// The harness's open project has no network approval, which a real start would ask for first.
	scope := upReviewScope{serve: &upServeJSON{Command: "dev --port 1", Watch: true, Egress: "open", Services: true}}
	doc, _, err := h.w.a.reviewUp(h.repo, h.w.p, false, scope)
	if err != nil {
		t.Fatal(err)
	}
	h.w.answers = &upAnswers{digest: doc.Digest, scope: scope}
	ups := func() int {
		data, _ := os.ReadFile(runtimeLog)
		return strings.Count(string(data), " up ")
	}
	out := captureTerminal(t, func() {
		h.run()
		wait.For(t, "the first start", func() bool { return h.count("start") == 1 })
		writeFile(t, compose, "services:\n  app:\n    image: alpine\n    environment: [A=1]\n")
		wait.For(t, "the refusal", func() bool { return h.count("stop") == 1 })
		time.Sleep(100 * time.Millisecond)
		h.interrupt()
	})
	if ups() != 1 || h.count("start") != 1 {
		t.Errorf("services started %d times and the dev server %d, want 1 and 1:\n%s", ups(), h.count("start"), out)
	}
	for _, want := range []string{"The services review changed since it was shown", "Review it again: coop up --serve --watch --json",
		"The services did not start; they start again on the next watched change."} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// A review authorizes the command and its access. Editing local watch
// patterns or a local preview port should not ask the same question again.
func TestUpServeReviewKeepsLocalPreviewSettingsLive(t *testing.T) {
	const mode = "box:\n  egress: filtered\n"
	repo := serveProject(t, mode+devServer, false)
	a, launched := serveReviewApp(t, repo, composeShim{})
	doc := serveReview(t, a, "--watch")
	changed := strings.Replace(devServer, "ports: [5173]", "ports: [5174]\n  watch: ['src/**/*.ts']", 1)
	if changed == devServer {
		t.Fatal("fixture lost the original preview port")
	}
	writeProjectYAML(t, repo, mode+changed)
	current := serveReview(t, a, "--watch")
	if current.Digest != doc.Digest || *launched != nil {
		t.Fatalf("preview changed the review or launched a command: %+v, %v", current, *launched)
	}
	if withoutWatch := serveReview(t, a); withoutWatch.Digest == doc.Digest {
		t.Fatal("a change to the watch switch must still change the review")
	}
}
