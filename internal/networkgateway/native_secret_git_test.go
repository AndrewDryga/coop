package networkgateway

import (
	"encoding/base64"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// boxGitCredential is the credential section the box's git config gets for a secret named GH_TOKEN
// (gitHubCredentialSection in internal/box, which cannot be imported here; its own test pins the
// same text and runs it through `git credential fill`).
const boxGitCredential = "[credential \"https://github.com\"]\n\thelper =\n" +
	"\thelper = \"!f() { test \\\"$1\\\" = get || exit 0; echo username=x-access-token; echo \\\"password=$GH_TOKEN\\\"; }; f\"\n"

// A real git push from a box, through the broker, to a stand-in github.com that serves smart HTTP
// with git's own http-backend and asks for Basic auth like GitHub does. With the two approved lines
// the push lands carrying the real token, while the box's git only ever held the decoy; a repository
// no line approves is refused with the 403 that names the line to add, and never sees the decoy.
func TestSecretBrokerCarriesAGitPushToGitHubWithTheRealToken(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	git := func(dir string, env []string, args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command(gitPath, args...)
		cmd.Dir = dir
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=" + filepath.Join(root, "gitconfig"), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS="}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	must := func(dir string, args ...string) {
		t.Helper()
		if out, err := git(dir, nil, args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	served := filepath.Join(root, "served")
	must(root, "init", "-q", "--bare", filepath.Join(served, "acme", "app.git"))
	must(filepath.Join(served, "acme", "app.git"), "config", "http.receivepack", "true")

	backend := &cgi.Handler{Path: gitPath, Args: []string{"http-backend"}, Dir: served,
		Env: []string{"GIT_PROJECT_ROOT=" + served, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + root}}
	real := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+testSecretValue))
	f := newSecretFixtureOn(t, "github.com", mustLines(t,
		"GET https://github.com/acme/app.git/info/refs",
		"POST https://github.com/acme/app.git/git-receive-pack"), nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != real {
			w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	})
	caFile := filepath.Join(root, "run-ca.pem")
	if err := os.WriteFile(caFile, f.runPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	gitConfig := "[user]\n\tname = Box\n\temail = box@example.com\n[http]\n\tproxy = " + f.proxy + "\n\tsslCAInfo = " + caFile + "\n" + boxGitCredential
	if err := os.WriteFile(filepath.Join(root, "gitconfig"), []byte(gitConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	must(root, "init", "-q", work)
	if err := os.WriteFile(filepath.Join(work, "README"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	must(work, "add", "README")
	must(work, "commit", "-q", "-m", "first")

	boxEnv := []string{"GH_TOKEN=" + testSecretDecoy}
	if out, err := git(work, boxEnv, "push", "https://github.com/acme/app.git", "HEAD:refs/heads/main"); err != nil {
		t.Fatalf("push through the broker: %v\n%s", err, out)
	}
	if out, err := git(filepath.Join(served, "acme", "app.git"), nil, "log", "-1", "--format=%s", "main"); err != nil || strings.TrimSpace(out) != "first" {
		t.Fatalf("the push did not land: %v %q", err, out)
	}
	pushed := false
	f.mu.Lock()
	for _, r := range f.received {
		if strings.Contains(r.Header.Get("Authorization"), testSecretDecoy) {
			t.Errorf("%s %s reached the upstream with the decoy", r.Method, r.URL)
		}
		pushed = pushed || r.Method == http.MethodPost && r.URL.Path == "/acme/app.git/git-receive-pack" && r.Header.Get("Authorization") == real
	}
	f.mu.Unlock()
	if !pushed {
		t.Fatal("receive-pack never reached the upstream with the real token in Basic auth")
	}

	before := f.count()
	out, err := git(work, boxEnv, "push", "https://github.com/acme/other.git", "HEAD:refs/heads/main")
	if err == nil || !strings.Contains(out, "403") {
		t.Fatalf("a push to a repository no line approves = %v\n%s", err, out)
	}
	if strings.Contains(out, testSecretValue) {
		t.Fatalf("the refusal showed the real token:\n%s", out)
	}
	denials, _ := f.broker.events.Drain(64)
	if len(denials) != 1 || denials[0].Reason != "secret_request_refused" || !strings.HasPrefix(denials[0].Request, "GET /acme/other.git/info/refs") {
		t.Fatalf("refusal events = %+v", denials)
	}
	if !strings.Contains(out, "- GET https://github.com/acme/other.git/info/refs") {
		t.Fatalf("git did not show the refusal naming the line to add:\n%s", out)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.received[before:] {
		if r.Header.Get("Authorization") != "" {
			t.Fatalf("%s %s reached the upstream with credentials", r.Method, r.URL)
		}
	}
}
