package agent

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
)

// antigravityWorkspaceURIs is agy's workspace_uris value for folders: a JSON array of file URIs.
func antigravityWorkspaceURIs(folders ...string) string {
	uris := make([]string, 0, len(folders))
	for _, folder := range folders {
		uris = append(uris, (&url.URL{Scheme: "file", Path: folder}).String())
	}
	data, _ := json.Marshal(uris)
	return string(data)
}

// writeAntigravityIndex writes agy's conversation index under home (the client's .gemini folder):
// one conversation per id in the folders given, and cache/last_conversations.json when last is set.
func writeAntigravityIndex(tb testing.TB, home string, conversations map[string][]string, last map[string]string) {
	tb.Helper()
	rows := make(map[string]string, len(conversations))
	for id, folders := range conversations {
		rows[id] = antigravityWorkspaceURIs(folders...)
	}
	writeAntigravityRows(tb, home, rows, last)
}

// writeAntigravityRows writes conversation_summaries.db rows with their raw workspace_uris text.
func writeAntigravityRows(tb testing.TB, home string, rows map[string]string, last map[string]string) {
	tb.Helper()
	state := filepath.Join(home, antigravityState)
	if err := os.MkdirAll(state, 0o700); err != nil {
		tb.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(state, "conversation_summaries.db"))
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS conversation_summaries (conversation_id TEXT PRIMARY KEY,
		workspace_uris TEXT, title TEXT, last_modified_time INTEGER, step_count INTEGER)`); err != nil {
		tb.Fatal(err)
	}
	for id, workspaces := range rows {
		if _, err := db.Exec(`INSERT OR REPLACE INTO conversation_summaries VALUES (?, ?, 'title', 1764915000, 3)`, id, workspaces); err != nil {
			tb.Fatal(err)
		}
	}
	if last != nil {
		data, err := json.Marshal(last)
		if err != nil {
			tb.Fatal(err)
		}
		mustWriteSessionHistory(tb, filepath.Join(state, "cache", "last_conversations.json"), string(data))
	}
}

func antigravityToken(t *testing.T, token map[string]any, top map[string]any) []byte {
	t.Helper()
	doc := map[string]any{"token": token}
	for key, value := range top {
		doc[key] = value
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// agy's own token file shape, as a signed-in home holds it.
func antigravitySignIn(t *testing.T, access, refresh, expiry string) map[string][]byte {
	t.Helper()
	token := map[string]any{"access_token": access, "token_type": "Bearer", "refresh_token": refresh, "expires_in": 3599}
	if expiry != "" {
		token["expiry"] = expiry
	}
	return map[string][]byte{antigravityTokenFile: antigravityToken(t, token, map[string]any{"auth_method": "consumer", "id_token_email": "user@example.com"})}
}

func TestAntigravityInspectNative(t *testing.T) {
	now := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)
	expiry := time.Date(2026, 12, 5, 7, 26, 43, 0, time.UTC)

	state, err := inspectAntigravityNative(map[string][]byte{"api-key": []byte("AIza-inert-key")}, now)
	if err != nil || state != (NativeCredentialState{Selection: antigravityAPIKey, Principal: "opaque-api-key", AccessToken: "AIza-inert-key", Ready: true, APIKey: true}) {
		t.Fatalf("API key = %+v, %v", state, err)
	}
	for name, key := range map[string]string{"empty": "", "newline": "key\nmore", "oversized": strings.Repeat("k", 4<<10+1)} {
		if _, err := inspectAntigravityNative(map[string][]byte{"api-key": []byte(key)}, now); err == nil {
			t.Errorf("%s API key accepted", name)
		}
	}

	state, err = inspectAntigravityNative(antigravitySignIn(t, "inert-access", "inert-refresh", "2026-12-05T07:26:43Z"), now)
	if err != nil || state.Selection != antigravityOAuth || state.Principal != `["user@example.com"]` || state.AccountID != "user@example.com" ||
		state.AccessToken != "inert-access" || !state.ExpiresAt.Equal(expiry) || !state.Refreshable || !state.Ready || state.APIKey {
		t.Fatalf("sign-in = %+v, %v", state, err)
	}
	// An expired access is still ready while the refresh token can renew it; without one it is not.
	if state, err := inspectAntigravityNative(antigravitySignIn(t, "inert-access", "inert-refresh", "2026-12-05T06:00:00Z"), now); err != nil || !state.Ready || !state.Refreshable {
		t.Errorf("expired renewable sign-in = %+v, %v", state, err)
	}
	if state, err := inspectAntigravityNative(antigravitySignIn(t, "inert-access", "", "2026-12-05T06:00:00Z"), now); err != nil || state.Ready || state.Refreshable {
		t.Errorf("expired access-only sign-in = %+v, %v; want known but not ready", state, err)
	}
	if state, err := inspectAntigravityNative(antigravitySignIn(t, "", "inert-refresh", ""), now); err != nil || !state.Ready || state.AccessToken != "" {
		t.Errorf("refresh-only sign-in = %+v, %v", state, err)
	}

	both := antigravitySignIn(t, "inert-access", "inert-refresh", "2026-12-05T07:26:43Z")
	both["api-key"] = []byte("AIza-inert-key")
	if _, err := inspectAntigravityNative(both, now); err == nil {
		t.Error("a sign-in beside an API key was accepted: one authority must be chosen")
	}
	if _, err := inspectAntigravityNative(map[string][]byte{}, now); err == nil {
		t.Error("a home with neither authority was accepted")
	}
	bearer := map[string]any{"access_token": "inert-access", "refresh_token": "inert-refresh", "expiry": "2026-12-05T07:26:43Z"}
	for name, data := range map[string][]byte{
		"not JSON":       []byte("{"),
		"empty":          nil,
		"scalar":         []byte(`"token"`),
		"no token":       []byte(`{"id_token_email":"user@example.com"}`),
		"scalar token":   []byte(`{"token":"inert-access","id_token_email":"user@example.com"}`),
		"bad expiry":     antigravityToken(t, map[string]any{"access_token": "inert-access", "expiry": "tomorrow"}, map[string]any{"id_token_email": "user@example.com"}),
		"numeric access": antigravityToken(t, map[string]any{"access_token": 7, "expiry": "2026-12-05T07:26:43Z"}, map[string]any{"id_token_email": "user@example.com"}),
		"other type":     antigravityToken(t, map[string]any{"access_token": "inert-access", "token_type": "MAC", "expiry": "2026-12-05T07:26:43Z"}, map[string]any{"id_token_email": "user@example.com"}),
		"no account":     antigravityToken(t, bearer, nil),
		"padded account": antigravityToken(t, bearer, map[string]any{"id_token_email": " user@example.com"}),
		"no grant":       antigravityToken(t, map[string]any{"token_type": "Bearer"}, map[string]any{"id_token_email": "user@example.com"}),
		"undated access": antigravityToken(t, map[string]any{"access_token": "inert-access"}, map[string]any{"id_token_email": "user@example.com"}),
		"oversized":      append([]byte(`{"token":{},"pad":"`), append(bytes.Repeat([]byte("x"), antigravityTokenLimit), '"', '}')...),
	} {
		if state, err := inspectAntigravityNative(map[string][]byte{antigravityTokenFile: data}, now); err == nil {
			t.Errorf("%s token file accepted: %+v", name, state)
		}
	}
}

func TestAntigravityTokenImportAndProjection(t *testing.T) {
	data := []byte(`{"token":{"access_token":"inert-access","token_type":"Bearer","refresh_token":"inert-refresh","expiry":"2026-12-05T07:26:43Z","expires_in":3599},"auth_method":"consumer","id_token_email":"user@example.com","future":{"kept":true}}`)
	imported, err := importAntigravityToken(data)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(imported, &doc); err != nil {
		t.Fatal(err)
	}
	token, _ := doc["token"].(map[string]any)
	if token["refresh_token"] != "inert-refresh" || doc["auth_method"] != "consumer" || doc["future"] == nil {
		t.Fatalf("import dropped part of agy's file: %s", imported)
	}
	for name, bad := range map[string]string{
		"no account":   `{"token":{"access_token":"inert-access","refresh_token":"inert-refresh"}}`,
		"no grant":     `{"token":{"token_type":"Bearer"},"id_token_email":"user@example.com"}`,
		"not a token":  `{"token":[1],"id_token_email":"user@example.com"}`,
		"foreign type": `{"token":{"access_token":"a","token_type":"MAC"},"id_token_email":"user@example.com"}`,
	} {
		if _, err := importAntigravityToken([]byte(bad)); err == nil {
			t.Errorf("%s imported", name)
		}
	}

	projected, err := projectAntigravityToken(data)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(projected, []byte("inert-refresh")) || bytes.Contains(projected, []byte("refresh_token")) {
		t.Fatalf("the access-only export kept the refresh token: %s", projected)
	}
	doc = nil
	if err := json.Unmarshal(projected, &doc); err != nil {
		t.Fatal(err)
	}
	token, _ = doc["token"].(map[string]any)
	if token["access_token"] != "inert-access" || token["token_type"] != "Bearer" || token["expiry"] != "2026-12-05T07:26:43Z" ||
		doc["id_token_email"] != "user@example.com" || doc["auth_method"] != "consumer" || doc["future"] == nil {
		t.Fatalf("the access-only export lost a field agy reads: %s", projected)
	}
	if _, err := projectAntigravityToken([]byte(`{"token":"x"}`)); err == nil {
		t.Fatal("a malformed token file was projected")
	}
	// The live-box projection is the same access-only export.
	antigravity, _ := Get("antigravity")
	live := antigravity.LiveCredentials()
	if len(live.Artifacts) != 1 || live.Artifacts[0].Name != antigravityTokenFile || !live.Artifacts[0].Primary {
		t.Fatalf("live artifacts = %+v", live.Artifacts)
	}
	if got, err := live.Artifacts[0].Project(data); err != nil || !bytes.Equal(got, projected) {
		t.Fatalf("live projection = %s, %v", got, err)
	}
}

func TestAntigravityCompleteNative(t *testing.T) {
	at := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)
	files := map[string][]byte{antigravityTokenFile: []byte(`{"token":{"access_token":"inert-old-access","token_type":"Bearer","refresh_token":"inert-old-refresh",` +
		`"expiry":"2026-12-05T06:00:00Z","expires_in":3599,"scope":"kept"},"auth_method":"consumer","id_token_email":"user@example.com","future":"kept"}`)}
	read := func(t *testing.T, next map[string][]byte) (map[string]any, map[string]any) {
		t.Helper()
		var doc map[string]any
		if err := json.Unmarshal(next[antigravityTokenFile], &doc); err != nil {
			t.Fatal(err)
		}
		token, _ := doc["token"].(map[string]any)
		return doc, token
	}

	next, err := completeAntigravityNative(files, []byte(`{"access_token":"inert-new-access","expires_in":3600,"token_type":"Bearer","scope":"ignored","id_token":"ignored"}`), at)
	if err != nil {
		t.Fatal(err)
	}
	doc, token := read(t, next)
	if token["access_token"] != "inert-new-access" || token["refresh_token"] != "inert-old-refresh" || token["expiry"] != "2026-12-05T08:00:00Z" ||
		token["expires_in"] != float64(3600) || token["scope"] != "kept" || doc["future"] != "kept" || doc["auth_method"] != "consumer" || doc["id_token_email"] != "user@example.com" {
		t.Fatalf("completed token file = %s", next[antigravityTokenFile])
	}
	if bytes.Contains(next[antigravityTokenFile], []byte("id_token\"")) {
		t.Fatalf("an answer field agy's file does not hold was written: %s", next[antigravityTokenFile])
	}
	if !bytes.Contains(files[antigravityTokenFile], []byte("inert-old-access")) {
		t.Fatal("completion changed the caller's files")
	}
	state, err := inspectAntigravityNative(next, at)
	if err != nil || state.AccessToken != "inert-new-access" || !state.ExpiresAt.Equal(at.Add(time.Hour)) || !state.Ready {
		t.Fatalf("completed state = %+v, %v", state, err)
	}

	next, err = completeAntigravityNative(files, []byte(`{"access_token":"inert-new-access","expires_in":3600,"refresh_token":"inert-new-refresh","token_type":"bearer"}`), at)
	if err != nil {
		t.Fatal(err)
	}
	if _, token := read(t, next); token["refresh_token"] != "inert-new-refresh" {
		t.Fatalf("a rotated refresh token was not kept: %s", next[antigravityTokenFile])
	}
	// The account is the stored one: a renewal answer cannot name another.
	next, err = completeAntigravityNative(files, []byte(`{"access_token":"inert-new-access","expires_in":3600,"id_token_email":"other@example.com"}`), at)
	if err != nil {
		t.Fatal(err)
	}
	if doc, _ := read(t, next); doc["id_token_email"] != "user@example.com" {
		t.Fatalf("the answer changed the account: %s", next[antigravityTokenFile])
	}

	for name, answer := range map[string]string{
		"not JSON":       `{`,
		"null":           `null`,
		"no access":      `{"expires_in":3600}`,
		"empty access":   `{"access_token":"","expires_in":3600}`,
		"no expiry":      `{"access_token":"inert-new-access"}`,
		"zero expiry":    `{"access_token":"inert-new-access","expires_in":0}`,
		"huge expiry":    `{"access_token":"inert-new-access","expires_in":99999999999}`,
		"other type":     `{"access_token":"inert-new-access","expires_in":3600,"token_type":"MAC"}`,
		"empty refresh":  `{"access_token":"inert-new-access","expires_in":3600,"refresh_token":""}`,
		"numeric type":   `{"access_token":"inert-new-access","expires_in":3600,"token_type":1}`,
		"broken refresh": `{"access_token":"inert-new-access","expires_in":3600,"refresh_token":"a\nb"}`,
	} {
		if next, err := completeAntigravityNative(files, []byte(answer), at); err == nil {
			t.Errorf("%s answer completed: %s", name, next[antigravityTokenFile])
		}
	}
	if _, err := completeAntigravityNative(map[string][]byte{"api-key": []byte("AIza-inert-key")}, []byte(`{"access_token":"a","expires_in":1}`), at); err == nil {
		t.Error("an API-key account took a sign-in renewal")
	}
	if _, err := completeAntigravityNative(map[string][]byte{}, []byte(`{"access_token":"a","expires_in":1}`), at); err == nil {
		t.Error("a home with no authority took a renewal")
	}
}

func TestAntigravityBrokerSeedsAndChecks(t *testing.T) {
	for _, family := range []string{antigravityAPIKey, antigravityOAuth} {
		seed, err := seedAntigravityBroker(family)
		if err != nil {
			t.Fatal(err)
		}
		// Both families share one home and write nothing into it; the family travels by env.
		if seed.Family != family || seed.Marker != antigravityBrokerMarker || len(seed.Files) != 0 || seed.Env[antigravityFamilyEnv] != family {
			t.Fatalf("%s seed = %+v", family, seed)
		}
		if key := seed.Env["GEMINI_API_KEY"]; (family == antigravityAPIKey) != (key == seed.Marker) {
			t.Fatalf("%s seed GEMINI_API_KEY = %q", family, key)
		}
		if err := checkAntigravityBroker(map[string][]byte{}, seed); err != nil {
			t.Fatalf("%s: an empty home fails the check: %v", family, err)
		}
		// The launcher lays down the placeholder token; either family accepts it in the home.
		if err := checkAntigravityBroker(map[string][]byte{antigravityTokenFile: []byte(antigravityPlaceholderToken)}, seed); err != nil {
			t.Fatalf("%s: the placeholder token fails the check: %v", family, err)
		}
		if err := checkAntigravityBroker(map[string][]byte{"api-key": []byte(seed.Marker)}, seed); !errors.Is(err, errNativeBrokerDiverged) {
			t.Fatalf("%s: a key file in the box home = %v, want divergence", family, err)
		}
		for name, token := range map[string]map[string]any{
			"real access":   {"access_token": "real-local-access", "token_type": "Bearer", "expiry": "2100-01-01T00:00:00Z"},
			"refresh token": {"access_token": seed.Marker, "token_type": "Bearer", "refresh_token": "real-local-refresh", "expiry": "2100-01-01T00:00:00Z"},
			"other type":    {"access_token": seed.Marker, "token_type": "MAC"},
		} {
			files := map[string][]byte{antigravityTokenFile: antigravityToken(t, token, map[string]any{"id_token_email": nativeBrokerEmail})}
			before := bytes.Clone(files[antigravityTokenFile])
			if err := checkAntigravityBroker(files, seed); !errors.Is(err, errNativeBrokerDiverged) {
				t.Errorf("%s: %s in the box home = %v, want divergence", family, name, err)
			}
			if !bytes.Equal(before, files[antigravityTokenFile]) {
				t.Errorf("%s: %s: the check changed the box's file", family, name)
			}
		}
		if err := checkAntigravityBroker(map[string][]byte{antigravityTokenFile: []byte("{")}, seed); !errors.Is(err, errNativeBrokerDiverged) {
			t.Errorf("%s: a malformed token file = %v, want divergence", family, err)
		}
	}
	grant, doc, _, err := parseAntigravityToken([]byte(antigravityPlaceholderToken))
	if err != nil || grant.Access != antigravityBrokerMarker || grant.Refresh != "" || grant.Kind != "Bearer" || grant.Email != nativeBrokerEmail ||
		!grant.Expiry.Equal(time.Unix(nativeBrokerExpiry, 0)) || string(doc["auth_method"]) != `"consumer"` {
		t.Fatalf("placeholder token = %+v, %v", grant, err)
	}
	if _, err := seedAntigravityBroker("vertex-ai"); err == nil {
		t.Error("an unqualified credential family was seeded")
	}
}

// The launcher's family setup, run as the launcher runs it: it selects agy's backend in settings.json
// (keeping every other setting), gives a signed-in box the placeholder token, never overwrites or
// follows an existing token, and does nothing outside a brokered box.
func TestAntigravityFamilySetupScript(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	run := func(t *testing.T, home, family string) {
		t.Helper()
		cmd := exec.Command("sh", "-c", "set -eu\n"+antigravityFamilyScript+"echo ran")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
		if family != "" {
			cmd.Env = append(cmd.Env, antigravityFamilyEnv+"="+family)
		}
		if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "ran" {
			t.Fatalf("setup with %q = %v: %s", family, err, out)
		}
	}
	state := func(home string) string { return filepath.Join(home, ".gemini", antigravityState) }
	settings := func(t *testing.T, home string) map[string]any {
		t.Helper()
		var doc map[string]any
		data, err := os.ReadFile(filepath.Join(state(home), "settings.json"))
		if err != nil || json.Unmarshal(data, &doc) != nil {
			t.Fatalf("settings.json = %q, %v", data, err)
		}
		return doc
	}

	home := t.TempDir()
	run(t, home, antigravityOAuth)
	token, err := os.ReadFile(filepath.Join(state(home), "antigravity-oauth-token"))
	if err != nil || strings.TrimSpace(string(token)) != antigravityPlaceholderToken {
		t.Fatalf("sign-in placeholder token = %q, %v", token, err)
	}
	if info, _ := os.Stat(filepath.Join(state(home), "antigravity-oauth-token")); info == nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("placeholder token mode = %v", info)
	}
	if doc := settings(t, home); doc["modelProvider"] != "" {
		t.Fatalf("sign-in modelProvider = %v", doc["modelProvider"])
	}

	// A switch to the API key keeps the user's settings and the token file, and selects the Gemini API.
	mustWrite(t, filepath.Join(state(home), "settings.json"), `{"modelProvider":"","theme":"dark"}`)
	run(t, home, antigravityAPIKey)
	if doc := settings(t, home); doc["modelProvider"] != "gemini" || doc["theme"] != "dark" {
		t.Fatalf("API-key settings = %v", doc)
	}
	run(t, home, antigravityOAuth)
	if doc := settings(t, home); doc["modelProvider"] != "" || doc["theme"] != "dark" {
		t.Fatalf("switched-back settings = %v", doc)
	}

	// An existing token is never replaced, and a link is never followed.
	existing := t.TempDir()
	mustWrite(t, filepath.Join(state(existing), "antigravity-oauth-token"), `{"token":{"access_token":"kept"}}`)
	run(t, existing, antigravityOAuth)
	if data, _ := os.ReadFile(filepath.Join(state(existing), "antigravity-oauth-token")); string(data) != `{"token":{"access_token":"kept"}}` {
		t.Fatalf("existing token rewritten: %s", data)
	}
	linked := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(state(linked), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(state(linked), "antigravity-oauth-token")); err != nil {
		t.Fatal(err)
	}
	run(t, linked, antigravityOAuth)
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("the setup followed a planted link: %v", err)
	}

	// A broken settings file is left for agy to report, and a launch still proceeds.
	broken := t.TempDir()
	mustWrite(t, filepath.Join(state(broken), "settings.json"), "{")
	run(t, broken, antigravityAPIKey)
	if data, _ := os.ReadFile(filepath.Join(state(broken), "settings.json")); string(data) != "{" {
		t.Fatalf("broken settings rewritten: %s", data)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(state(broken), "settings.json.coop-*")); len(leftovers) != 0 {
		t.Fatalf("temporary settings left behind: %v", leftovers)
	}

	// Outside a brokered box (a sign-in, an unknown family) nothing is written.
	for _, family := range []string{"", "vertex-ai"} {
		plain := t.TempDir()
		run(t, plain, family)
		if _, err := os.Stat(filepath.Join(plain, ".gemini")); !os.IsNotExist(err) {
			t.Fatalf("setup with %q wrote into the home: %v", family, err)
		}
	}
}

func TestAntigravityBrokerRoutes(t *testing.T) {
	routes, err := antigravityBrokerRoutes(antigravityAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	// The conversation streams; search_web's one grounded call is a plain generateContent.
	if want := []NativeBrokerRoute{{Host: "generativelanguage.googleapis.com", Method: "POST", Path: "/v1beta/models/", Segment: "token",
		Suffix: ":streamGenerateContent", Query: "alt=sse", Header: "X-Goog-Api-Key"},
		{Host: "generativelanguage.googleapis.com", Method: "POST", Path: "/v1beta/models/", Segment: "token",
			Suffix: ":generateContent", Header: "X-Goog-Api-Key", WebSearch: true}}; !slices.EqualFunc(routes, want, func(a, b NativeBrokerRoute) bool {
		return a.Host == b.Host && a.Method == b.Method && a.Path == b.Path && a.Segment == b.Segment && a.Suffix == b.Suffix &&
			a.Query == b.Query && a.Header == b.Header && a.HeaderPrefix == b.HeaderPrefix && !a.CredentialFree && a.WebSearch == b.WebSearch
	}) {
		t.Fatalf("API-key routes = %+v", routes)
	}

	routes, err = antigravityBrokerRoutes(antigravityOAuth)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, route := range routes {
		if route.Header != "Authorization" || route.HeaderPrefix != "Bearer " || route.CredentialFree {
			t.Errorf("route %s%s does not send the account's bearer: %+v", route.Host, route.Path, route)
		}
		path := route.Method + " " + route.Host + route.Path + "?" + route.Query
		if route.WebSearch {
			path += " (web search)"
		}
		paths = append(paths, path)
	}
	want := []string{
		"POST daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist?",
		"POST daily-cloudcode-pa.googleapis.com/v1internal:onboardUser?",
		"POST daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary?",
		"POST daily-cloudcode-pa.googleapis.com/v1internal:fetchAdminControls?",
		"POST daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels?",
		"POST daily-cloudcode-pa.googleapis.com/v1internal:fetchUserInfo?",
		"POST daily-cloudcode-pa.googleapis.com/v1internal:listExperiments?",
		"POST daily-cloudcode-pa.googleapis.com/v1internal:writeTrajectoryAcls?",
		"POST daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse",
		"POST daily-cloudcode-pa.googleapis.com/v1internal:generateContent? (web search)",
		"GET www.googleapis.com/oauth2/v2/userinfo?",
	}
	if !slices.Equal(paths, want) {
		t.Fatalf("sign-in routes =\n%s\nwant\n%s", strings.Join(paths, "\n"), strings.Join(want, "\n"))
	}
	// agy's telemetry (play.googleapis.com) is refused, never forwarded with the account's bearer.
	for _, route := range routes {
		if strings.HasPrefix(route.Host, "play.") {
			t.Errorf("the broker forwards telemetry: %+v", route)
		}
	}
	if _, err := antigravityBrokerRoutes("vertex-ai"); err == nil {
		t.Error("an unqualified credential family has routes")
	}
}

func TestAntigravityUsageHistory(t *testing.T) {
	transcript := `{"step_index":0,"source":"USER","type":"USER_INPUT","status":"DONE","created_at":"2026-12-05T06:26:40Z","content":"go"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-05T06:26:43Z","model":"gemini-3.8-flash-medium","input_tokens":600,"cache_read_tokens":400,"output_tokens":30,"content":"Checking.","tool_calls":[{"name":"run_command"}]}
not json
{"step_index":2,"source":"SYSTEM","type":"GENERIC","status":"DONE","created_at":"2026-12-05T06:26:44Z"}
{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-05T06:26:45Z","model":"gemini-3.8-flash-medium","input_tokens":9,"output_tokens":9}
{"step_index":3,"source":"USER","type":"PLANNER_RESPONSE","created_at":"2026-12-05T06:26:46Z","model":"gemini-3.8-flash-medium","input_tokens":9,"output_tokens":9}
{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-05T06:26:47Z","model":"","input_tokens":9,"output_tokens":9}
{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-05T06:26:48Z","model":"gemini-3.8-flash-medium","output_tokens":9}
{"step_index":6,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-05T06:26:49Z","model":"gemini-3.8-flash-medium","input_tokens":9}
{"step_index":7,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-05T06:26:50Z","model":"gemini-3.8-flash-medium","input_tokens":700,"output_tokens":40}
`
	history, err := antigravityUsageHistory(strings.NewReader(transcript))
	if err != nil || !history.Partial || len(history.Events) != 2 {
		t.Fatalf("history = %+v, %v", history, err)
	}
	first, second := history.Events[0], history.Events[1]
	if first.ID != "2026-12-05T06:26:40Z:1" || first.Model != "gemini-3.8-flash-medium" || !first.Time.Equal(time.Date(2026, 12, 5, 6, 26, 43, 0, time.UTC)) ||
		first.Input != 600 || first.Read != 400 || first.Output != 30 || first.Write != 0 || !first.WriteKnown || !first.ContextKnown || !first.Approximate {
		t.Fatalf("model step = %+v", first)
	}
	if second.ID != "2026-12-05T06:26:40Z:7" || second.Input != 700 || second.Read != 0 || second.Output != 40 {
		t.Fatalf("model step without cached input = %+v", second)
	}
	// A second read of the same file, or of a copy, names the same events.
	again, _ := antigravityUsageHistory(strings.NewReader(transcript))
	if !slices.EqualFunc(history.Events, again.Events, func(a, b UsageEvent) bool { return a.ID == b.ID }) {
		t.Fatalf("event IDs are not stable: %+v / %+v", history.Events, again.Events)
	}
	if history, _ := antigravityUsageHistory(strings.NewReader("not json\n{}\n")); len(history.Events) != 0 {
		t.Fatalf("a transcript with no steps produced events: %+v", history.Events)
	}

	antigravity, _ := Get("antigravity")
	usage := antigravity.Usage()
	for file, want := range map[string]bool{
		"brain/88342547-85d7-4461-8f6d-89890cf60034/.system_generated/logs/transcript_full.jsonl": true,
		"brain/88342547-85d7-4461-8f6d-89890cf60034/.system_generated/logs/transcript.jsonl":      false,
		"brain/88342547-85d7-4461-8f6d-89890cf60034/transcript_full.jsonl":                        false,
	} {
		if got := usage.HistoryFile(file); got != want {
			t.Errorf("HistoryFile(%s) = %v, want %v", file, got, want)
		}
	}
	if !slices.Equal(usage.HistoryDirs, []string{"antigravity-cli/brain"}) {
		t.Errorf("history dirs = %v", usage.HistoryDirs)
	}
}

func TestAntigravityUsagePrice(t *testing.T) {
	event := UsageEvent{ID: "e", Model: "gemini-3.8-flash", Time: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
		Input: 1_000_000, Read: 1_000_000, Output: 1_000_000, WriteKnown: true, ContextKnown: true}
	base, ok := antigravityUsagePrice(event)
	if !ok || base != .75+.075+3.75 {
		t.Fatalf("gemini-3.8-flash = %v, %v", base, ok)
	}
	for _, suffix := range []string{"-low", "-medium", "-high", "-xhigh", "-max"} {
		suffixed := event
		suffixed.Model += suffix
		if value, ok := antigravityUsagePrice(suffixed); !ok || value != base {
			t.Errorf("%s = %v, %v; want the family's %v", suffixed.Model, value, ok, base)
		}
	}
	for _, model := range []string{"gemini-2.5-pro", "gemini-4-live-medium", "gemini-3.8-flash-ultra", "claude-sonnet-4-6", ""} {
		unknown := event
		unknown.Model = model
		if value, ok := antigravityUsagePrice(unknown); ok {
			t.Errorf("unknown model %q priced at %v", model, value)
		}
	}
	for model, want := range map[string]string{
		"gemini-3.8-flash-medium": "gemini-3.8-flash", "gemini-3.5-flash-lite": "gemini-3.5-flash-lite",
		"gemini-3.1-pro-max": "gemini-3.1-pro", "gemini-3.1-pro": "gemini-3.1-pro",
	} {
		if got := antigravityModelFamily(model); got != want {
			t.Errorf("antigravityModelFamily(%s) = %s, want %s", model, got, want)
		}
	}
}

func TestAntigravitySessions(t *testing.T) {
	cleanCmdEnv(t)
	cfg := &config.Config{}
	home := t.TempDir()
	ws, other := "/tmp/w", "/tmp/other"
	const (
		mine     = "88342547-85d7-4461-8f6d-89890cf60034"
		shared   = "11111111-2222-4333-8444-555555555555"
		foreign  = "22222222-2222-4333-8444-555555555555"
		lastOnly = "33333333-2222-4333-8444-555555555555"
		fresh    = "44444444-2222-4333-8444-555555555555"
	)
	antigravity, _ := Get("antigravity")
	if ids := antigravitySessionIDs(home, ws); len(ids) != 0 {
		t.Fatalf("a home with no index lists %v", ids)
	}
	writeAntigravityRows(t, home, map[string]string{
		mine:     `["file:///tmp/w"]`, // agy's own spelling of the workspace
		shared:   antigravityWorkspaceURIs(other, ws),
		foreign:  antigravityWorkspaceURIs(other),
		"--help": antigravityWorkspaceURIs(ws), // not a conversation ID
	}, map[string]string{ws: lastOnly, other: foreign})
	if got, want := antigravitySessionIDs(home, ws), []string{shared, lastOnly, mine}; !slices.Equal(got, want) {
		t.Fatalf("session IDs = %v, want %v", got, want)
	}
	if got := antigravity.(SessionDiscoverer).SessionIDs(home, other); !slices.Equal(got, []string{shared, foreign}) {
		t.Fatalf("other workspace's IDs = %v", got)
	}

	if cmd, ok := antigravity.Resume(cfg, home, ws, mine); !ok || !slices.Equal(cmd, []string{"agy", "--dangerously-skip-permissions", "--conversation", mine}) {
		t.Fatalf("Resume = %v, %v", cmd, ok)
	}
	if cmd, ok := antigravity.Resume(cfg, home, ws, foreign); ok || !slices.Equal(cmd, antigravity.Interactive(cfg)) {
		t.Fatalf("Resume of another workspace's conversation = %v, %v", cmd, ok)
	}
	if _, ok := antigravity.Resume(cfg, home, ws, "--help"); ok {
		t.Fatal("Resume took a non-UUID id")
	}

	// A run that wrote nothing lists nothing, though the folder has a last conversation; a new
	// conversation and a continued one are both the run's.
	conversation := func(id, content string) {
		mustWriteSessionHistory(t, filepath.Join(home, antigravityState, "conversations", id+".db"), content)
	}
	conversation(mine, "turn 1")
	conversation(lastOnly, "turn 1")
	watcher := antigravity.(interface {
		WatchSessions(home, cwd string) func() []string
	})
	if got := watcher.WatchSessions(home, ws)(); len(got) != 0 {
		t.Fatalf("watch of a run that wrote nothing = %v, want none", got)
	}
	watch := watcher.WatchSessions(home, ws)
	writeAntigravityRows(t, home, map[string]string{fresh: antigravityWorkspaceURIs(ws)}, map[string]string{ws: mine})
	conversation(mine, "turn 1, turn 2")
	if got := watch(); !slices.Equal(got, []string{fresh, mine}) {
		t.Fatalf("watch after a run = %v, want the new and the continued conversation", got)
	}
	// A conversation file that is a link is never followed, so a write to its target is not the run's.
	target := filepath.Join(home, antigravityState, "conversations", "x.db")
	mustWriteSessionHistory(t, target, "turn 1")
	link := filepath.Join(home, antigravityState, "conversations", shared+".db")
	if err := os.Symlink("x.db", link); err != nil {
		t.Fatal(err)
	}
	watch = watcher.WatchSessions(home, ws)
	mustWriteSessionHistory(t, target, "turn 1, turn 2")
	if got := watch(); len(got) != 0 {
		t.Fatalf("watch after a write through a link = %v, want none", got)
	}

	// Coop reads a private copy of agy's index: a link in its place is refused, and so is a linked
	// last-conversation record.
	linked := t.TempDir()
	writeAntigravityIndex(t, linked, map[string][]string{mine: {ws}}, map[string]string{ws: mine})
	victim := t.TempDir()
	if err := os.MkdirAll(filepath.Join(victim, antigravityState, "cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"conversation_summaries.db", "cache/last_conversations.json"} {
		if err := os.Symlink(filepath.Join(linked, antigravityState, name), filepath.Join(victim, antigravityState, name)); err != nil {
			t.Fatal(err)
		}
	}
	if ids := antigravitySessionIDs(victim, ws); len(ids) != 0 {
		t.Fatalf("followed a linked index: %v", ids)
	}
	if ids := antigravitySessionIDs(linked, ws); !slices.Equal(ids, []string{mine}) {
		t.Fatalf("the real index lists %v", ids)
	}
	// A file that is not SQLite reads as no conversations.
	broken := t.TempDir()
	mustWriteSessionHistory(t, filepath.Join(broken, antigravityState, "conversation_summaries.db"), "not a database")
	if ids := antigravitySessionIDs(broken, ws); len(ids) != 0 {
		t.Fatalf("a corrupt index lists %v", ids)
	}
	if ids := antigravityWorkspaceConversations(home, ws); slices.Contains(ids, lastOnly) {
		t.Fatalf("the index lists the last-conversation record's ID itself: %v", ids)
	}
}

func TestAntigravitySessionCommands(t *testing.T) {
	antigravity, _ := Get("antigravity")
	discoverer := antigravity.(SessionDiscoverer)
	for _, args := range [][]string{nil, {"-p", "go"}, {"--conversation", "11111111-2222-4333-8444-555555555555"}, {"--model", "gemini-3.8-flash"}} {
		if !discoverer.ProducesSession(args) {
			t.Errorf("%q should produce a conversation", args)
		}
	}
	for _, args := range [][]string{{"acp"}, {"mcp", "list"}, {"models"}, {"--version"}, {"-h"}, {"update"}} {
		if discoverer.ProducesSession(args) {
			t.Errorf("%q should not produce a conversation", args)
		}
	}
	for cmd, want := range map[string]bool{
		"agy --dangerously-skip-permissions":           true,
		"agy --model acp":                              true, // a value, not the subcommand
		"agy --conversation 11111111-2222-4333-8444-5": true,
		"agy -p go":                       false,
		"agy acp":                         false,
		"agy mcp list":                    false,
		"agy --output-format stream-json": false,
	} {
		if got := antigravity.InteractiveInvocation(strings.Fields(cmd)); got != want {
			t.Errorf("InteractiveInvocation(%s) = %v, want %v", cmd, got, want)
		}
	}
	id := "88342547-85d7-4461-8f6d-89890cf60034"
	if !antigravity.ACPMissingTranscript(id, "Session not found: "+id) || antigravity.ACPMissingTranscript(id, "Session not found: other") ||
		antigravity.ACPMissingTranscript(id, "internal error") {
		t.Error("ACPMissingTranscript does not match agy's exact answer")
	}
	if !antigravity.ACPFinalChunk(nil) || antigravity.ACPProgressChunk(nil) {
		t.Error("every agy ACP chunk is answer text")
	}
}

func TestAntigravityAdapterLayout(t *testing.T) {
	if HomeDir("antigravity") != ".gemini" || ProjectDir("antigravity") != ".agents" {
		t.Fatalf("antigravity home %q, project dir %q", HomeDir("antigravity"), ProjectDir("antigravity"))
	}
	for _, name := range []string{"claude", "codex", "grok"} {
		if HomeDir(name) != "."+name {
			t.Errorf("%s home = %q", name, HomeDir(name))
		}
	}
	if HomeDir("nope") != ".nope" || ProjectDir("nope") != ".nope" {
		t.Error("an unknown agent's folders changed")
	}
	antigravity, _ := Get("antigravity")
	if antigravity.ModelEnv() != "" || antigravity.EffortEnv() != "" || antigravity.InstructionFile() != "AGENTS.md" {
		t.Errorf("model env %q, effort env %q, instruction file %q", antigravity.ModelEnv(), antigravity.EffortEnv(), antigravity.InstructionFile())
	}
	if spec := antigravity.Effort(); spec.Style != EffortFlagSplit || spec.Flag != "--effort" || spec.Validate != nil {
		t.Errorf("effort = %+v; agy judges the level itself", spec)
	}
	if file, env := antigravity.AuthMarker(); file != "antigravity-cli/antigravity-oauth-token" || env != "GEMINI_API_KEY" {
		t.Errorf("auth marker = %q, %q", file, env)
	}
	if keys := antigravity.CredentialEnvKeys(); !slices.Equal(keys, []string{"GEMINI_API_KEY"}) {
		t.Errorf("credential env keys = %v", keys)
	}
	if login := antigravity.Login(nil); !slices.Equal(login, []string{"agy", "acp", "--login"}) {
		t.Errorf("login = %v", login)
	}
	// agy drops a definition that names a model, so the file never carries one.
	file, content := antigravity.NativeSubagents().Render(NativeSubagent{Name: "coop-fast", Description: "Use for: edits.", Model: "gemini-3.8-flash", Prompt: "Be quick."})
	if file != "coop-fast.md" || !strings.Contains(content, "name: coop-fast\n") || !strings.HasSuffix(content, "Be quick.\n") || strings.Contains(content, "model") {
		t.Errorf("subagent %s =\n%s", file, content)
	}
}

func TestAntigravityMCPMount(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir, HomeInBox: "/home/node"}
	antigravity, _ := Get("antigravity")
	if wiring, err := antigravity.MCP(cfg, "/workspace"); err != nil || len(wiring.Mounts) != 0 || len(wiring.RequiredEnv) != 0 {
		t.Fatalf("MCP without a shared file = %+v, %v", wiring, err)
	}
	cfg.MCPFile = filepath.Join(dir, "mcp.json")
	mustWrite(t, cfg.MCPFile, `{"mcpServers":{"remote":{"url":"https://mcp.example/mcp","headers":{"X-Tenant":"${TENANT}"},"bearer_token_env_var":"MCP_TOKEN"},"local":{"command":"node","args":["s.js"]}}}`)
	wiring, err := antigravity.MCP(cfg, "/workspace")
	if err != nil || len(wiring.Mounts) != 1 || !slices.Equal(wiring.RequiredEnv, []string{"MCP_TOKEN", "TENANT"}) {
		t.Fatalf("MCP = %+v, %v", wiring, err)
	}
	if m := wiring.Mounts[0]; m.BoxPath != "/home/node/.gemini/config/mcp_config.json" || !m.ResolveEnv || !strings.Contains(m.Content, `"serverUrl": "https://mcp.example/mcp"`) {
		t.Fatalf("mount = %+v", m)
	}
	mustWrite(t, cfg.MCPFile, `{"mcpServers":{"legacy":{"type":"sse","url":"https://mcp.example/sse"}}}`)
	if _, err := antigravity.MCP(cfg, "/workspace"); err == nil || !strings.Contains(err.Error(), "legacy") {
		t.Fatalf("an SSE server = %v, want a refusal naming it", err)
	}
}

func TestAntigravityLockedClients(t *testing.T) {
	antigravity, _ := Get("antigravity")
	for arch, want := range map[string]struct{ url, digest string }{
		"amd64": {"https://storage.googleapis.com/antigravity-public/antigravity-cli/1.6.1-5833254750781440/linux-x64/cli_linux_x64.tar.gz",
			"773d7e6bdcd48d5d522e09ffa100b56d3247a95d570f41ad72fe4ce4dd2f963b"},
		"arm64": {"https://storage.googleapis.com/antigravity-public/antigravity-cli/1.6.1-5833254750781440/linux-arm/cli_linux_arm64.tar.gz",
			"ca5075ade756035c111c4e7a94387e28aa51d07e2eba7f3cdebd44a01ae895aa"},
	} {
		t.Run(arch, func(t *testing.T) {
			platform := ClientPlatform{"linux", arch, "glibc"}
			clients := antigravity.LockedClients(platform)
			if len(clients) != 2 || clients[0].Client != egress.ClientCLI || clients[1].Client != egress.ClientACP {
				t.Fatalf("clients = %+v", clients)
			}
			for _, client := range clients {
				native := client.NativeArtifact
				if native == nil || native.URL != want.url || native.SHA256 != want.digest || native.Member != "antigravity" ||
					native.Destination != "/opt/coop/clients/native/agy" || client.Binary != "agy" || client.Version != "1.6.1" || client.Package != "" ||
					!slices.Equal(client.Exec, []string{"/opt/coop/clients/native/agy"}) ||
					!slices.Equal(client.RequiredExecutables, []LockedExecutable{{Path: "/opt/coop/clients/native/agy", Version: "1.6.1"}}) {
					t.Fatalf("client = %+v, artifact %+v", client, native)
				}
			}
			closure, err := LockedClientClosure(platform)
			if err != nil {
				t.Fatal(err)
			}
			var pinned []LockedClient
			for _, client := range closure.Clients {
				if client.Provider == "antigravity" {
					pinned = append(pinned, client)
				}
			}
			if len(pinned) != 2 || !strings.Contains(string(closure.Files["launchers/agy"]), "exec '/opt/coop/clients/native/agy' \"$@\"") {
				t.Fatalf("closure pins %+v; launcher %q", pinned, closure.Files["launchers/agy"])
			}
			// The other platform's archive, a plain .gz, or another member is refused even with the right digest.
			other := "linux-arm/cli_linux_arm64"
			if arch == "arm64" {
				other = "linux-x64/cli_linux_x64"
			}
			for name, mutate := range map[string]func(*LockedNativeArtifact){
				"other platform": func(a *LockedNativeArtifact) {
					a.URL = "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.6.1-5833254750781440/" + other + ".tar.gz"
				},
				"other release": func(a *LockedNativeArtifact) { a.URL = strings.Replace(a.URL, "1.6.1-", "1.6.2-", 1) },
				"plain gz":      func(a *LockedNativeArtifact) { a.URL = strings.TrimSuffix(a.URL, ".tar.gz") + ".gz" },
				"other member":  func(a *LockedNativeArtifact) { a.Member = "agy" },
				"no member":     func(a *LockedNativeArtifact) { a.Member = "" },
				"short digest":  func(a *LockedNativeArtifact) { a.SHA256 = a.SHA256[:63] },
				"other host": func(a *LockedNativeArtifact) {
					a.URL = strings.Replace(a.URL, "storage.googleapis.com", "example.com", 1)
				},
				"query":          func(a *LockedNativeArtifact) { a.URL += "?x=1" },
				"nested member":  func(a *LockedNativeArtifact) { a.Member = "bin/antigravity" },
				"dot-dot member": func(a *LockedNativeArtifact) { a.Member = ".." },
			} {
				c, err := LockedClientClosure(platform)
				if err != nil {
					t.Fatal(err)
				}
				for i := range c.Clients {
					if c.Clients[i].Provider == "antigravity" {
						artifact := *c.Clients[i].NativeArtifact
						mutate(&artifact)
						c.Clients[i].NativeArtifact = &artifact
					}
				}
				if validateClientClosure(c.Platform, c.Files, c.Clients) == nil {
					t.Errorf("%s: accepted %+v", name, c.Clients[0].NativeArtifact)
				}
			}
		})
	}
	if clients := antigravity.LockedClients(ClientPlatform{"linux", "arm64", "musl"}); clients != nil {
		t.Fatalf("musl clients = %+v", clients)
	}
}

// Filtered networking serves both families, each through its own hosts.
func TestAntigravityNetworkFamilies(t *testing.T) {
	a := antigravityAgent{}
	for marker, want := range map[bool]NetworkAuthSelection{true: {AuthMode: "access-file"}, false: {AuthMode: "api-key", EnvKey: "GEMINI_API_KEY"}} {
		if got, err := a.NetworkAuthSelection(t.TempDir(), marker); err != nil || got != want {
			t.Errorf("marker %v: NetworkAuthSelection = %+v, %v; want %+v", marker, got, err, want)
		}
	}
	for mode, hosts := range map[string][]string{"api-key": {"generativelanguage.googleapis.com"}, "access-file": {"daily-cloudcode-pa.googleapis.com", "oauth2.googleapis.com", "www.googleapis.com"}, "": {"daily-cloudcode-pa.googleapis.com", "oauth2.googleapis.com", "www.googleapis.com"}} {
		bundle, err := a.NetworkBundle(NetworkBundleInput{Client: egress.ClientCLI, AuthMode: mode})
		if err != nil {
			t.Fatalf("%q: %v", mode, err)
		}
		var got []string
		for _, rule := range bundle.Core {
			got = append(got, rule.To.Domain)
		}
		if !slices.Equal(got, hosts) {
			t.Errorf("%q bundle hosts = %v, want %v", mode, got, hosts)
		}
		for _, host := range got {
			if strings.Contains(host, "auto-updater") || host == "play.googleapis.com" {
				t.Errorf("%q bundle admits %s", mode, host)
			}
		}
	}
	if _, err := a.NetworkBundle(NetworkBundleInput{Client: egress.ClientCLI, AuthMode: "vertex"}); err == nil {
		t.Error("an unqualified auth mode got a bundle")
	}
}

// The consult usage row comes from agy's result event; a result without a duration still yields a
// row, just without provider time.
func TestAntigravityConsultUsageRow(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	filter := `def token: type=="number" and isfinite and floor==. and .>=0 and .<=1000000000; ` + antigravityConsultUsage
	for name, test := range map[string]struct{ stream, want string }{
		"with duration":    {`{"event":"result","result":{"status":"SUCCESS","duration_seconds":3.0596,"usage":{"input_tokens":1800,"output_tokens":90,"cache_read_tokens":1200}}}`, `{"fresh":1800,"read":1200,"output":90,"duration":3059,"input":3000}`},
		"without duration": {`{"event":"result","result":{"status":"SUCCESS","usage":{"input_tokens":10,"output_tokens":2}}}`, `{"fresh":10,"output":2,"input":10}`},
		"failed run":       {`{"event":"result","result":{"status":"ERROR","usage":{"input_tokens":10,"output_tokens":2}}}`, ``},
	} {
		cmd := exec.Command("jq", "-sc", filter)
		cmd.Stdin = strings.NewReader(test.stream + "\n")
		out, err := cmd.Output()
		if err != nil || strings.TrimSpace(string(out)) != test.want {
			t.Errorf("%s: usage row = %q, %v; want %q", name, out, err, test.want)
		}
	}
}

// The box writes agy's index, so a crafted one must not stall or flood the host's reader: a view
// that never ends is refused before it runs, and an oversized row is skipped.
func TestAntigravityIndexRefusesCraftedDatabases(t *testing.T) {
	ws := "/tmp/w"
	const id = "88342547-85d7-4461-8f6d-89890cf60034"
	for name, schema := range map[string][]string{
		"endless view": {`CREATE VIEW conversation_summaries AS WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT '` + id + `' AS conversation_id, '["file:///tmp/w"]' AS workspace_uris FROM c`},
		"huge value": {`CREATE TABLE conversation_summaries (conversation_id text, workspace_uris text)`,
			`INSERT INTO conversation_summaries VALUES ('` + id + `', '["file:///tmp/w",' || printf('"%.*c"', 70000, 'x') || ']')`},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			state := filepath.Join(home, antigravityState)
			if err := os.MkdirAll(state, 0o700); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", filepath.Join(state, "conversation_summaries.db"))
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range schema {
				if _, err := db.Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			_ = db.Close()
			done := make(chan []string, 1)
			go func() { done <- antigravityWorkspaceConversations(home, ws) }()
			select {
			case ids := <-done:
				if len(ids) != 0 {
					t.Fatalf("a crafted index listed %v", ids)
				}
			case <-time.After(antigravityIndexDeadline + 5*time.Second):
				t.Fatal("a crafted index stalled the reader")
			}
		})
	}
}

// Code Assist's quota summary becomes coop's buckets: grouped buckets carry their group's name, a
// bucket listed twice counts once, a disabled one is left out, and an out-of-range fraction is unknown.
func TestAntigravityQuotaSummary(t *testing.T) {
	var summary antigravityQuotaSummary
	if err := json.Unmarshal([]byte(`{"buckets":[{"bucketId":"weekly","displayName":"Weekly","remainingFraction":0.5,"remainingAmount":"40","resetTime":"2026-12-08T00:00:00Z"},
		{"bucketId":"off","displayName":"Off","disabled":true,"remainingFraction":1}],
		"groups":[{"displayName":"Pro models","buckets":[{"bucketId":"pro","displayName":"Daily","remainingFraction":1.5,"remainingAmount":12},{"bucketId":"weekly","displayName":"Weekly"}]}]}`), &summary); err != nil {
		t.Fatal(err)
	}
	quota := summary.quota("Google AI Pro")
	if quota.Plan != "Google AI Pro" || len(quota.Buckets) != 2 {
		t.Fatalf("quota = %+v", quota)
	}
	weekly, pro := quota.Buckets[0], quota.Buckets[1]
	if weekly.Name != "Weekly" || weekly.Used == nil || *weekly.Used != 50 || weekly.Remaining != "40" || !weekly.Reset.Equal(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("weekly bucket = %+v", weekly)
	}
	if pro.Name != "Pro models · Daily" || pro.Used != nil || pro.Remaining != "12" {
		t.Errorf("grouped bucket = %+v", pro)
	}
	// A free account's live answer (2026-12-05): one group, one weekly bucket named by its window.
	var live antigravityQuotaSummary
	if err := json.Unmarshal([]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","displayName":"Weekly Limit Remaining","window":"weekly","resetTime":"2026-12-12T02:27:14Z","description":"You have used some of your weekly limit.","remainingFraction":0.9571696}],"displayName":"Gemini Models","description":"Models within this group: Gemini 4 Hydrogen"}],"description":"Within each group, models share a weekly limit."}`), &live); err != nil {
		t.Fatal(err)
	}
	got := live.quota("Antigravity Starter Quota")
	if len(got.Buckets) != 1 || got.Buckets[0].Name != "Gemini Models · weekly" || got.Buckets[0].Used == nil || *got.Buckets[0].Used < 4.28 || *got.Buckets[0].Used > 4.29 ||
		!got.Buckets[0].Reset.Equal(time.Date(2026, 12, 12, 2, 27, 14, 0, time.UTC)) {
		t.Fatalf("live quota = %+v", got)
	}
}

// agy keeps its index in WAL mode; while a box still runs, the newest conversations sit only in the
// log. The reader's private copy replays that log.
func TestAntigravityIndexReadsAnUncheckpointedLog(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, antigravityState)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(state, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	const id = "14a1076d-4449-4c3f-8cb5-377ef1cc57d3"
	for _, statement := range []string{
		"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0",
		"CREATE TABLE conversation_summaries (conversation_id text PRIMARY KEY, workspace_uris text NOT NULL)",
		`INSERT INTO conversation_summaries VALUES ('` + id + `', '["file:///private/tmp/repo"]')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Stat(filepath.Join(state, "conversation_summaries.db-wal")); err != nil || info.Size() == 0 {
		t.Fatalf("the fixture has no unfolded log: %v", err)
	}
	if got := antigravityWorkspaceConversations(home, "/private/tmp/repo"); !slices.Equal(got, []string{id}) {
		t.Fatalf("conversations = %v, want the one only the log holds", got)
	}
	mustWriteSessionHistory(t, filepath.Join(state, "conversations", id+".db"), "history")
	copy := t.TempDir()
	ids, err := ImportForkHistory(t.Context(), antigravityAgent{}, home, copy, "/private/tmp/repo", time.Time{})
	if err != nil || !ids[id] || !slices.Equal(antigravityWorkspaceConversations(copy, "/private/tmp/repo"), []string{id}) {
		t.Fatalf("lost uncheckpointed conversation on import: %v, %v", ids, err)
	}
}

func TestAntigravityForkHistoryRecallOnly(t *testing.T) {
	const id = "14a1076d-4449-4c3f-8cb5-377ef1cc57d3"
	const cwd = "/repo"
	from := t.TempDir()
	state := filepath.Join(from, antigravityState)
	mustWriteSessionHistory(t, filepath.Join(state, "cache", "last_conversations.json"), `{"/repo":"`+id+`"}`)
	for _, exists := range []bool{false, true} {
		if exists {
			mustWriteSessionHistory(t, filepath.Join(state, "conversations", id+".db"), "history")
		}
		dest := t.TempDir()
		ids, err := ImportForkHistory(t.Context(), antigravityAgent{}, from, dest, cwd, time.Time{})
		if err != nil || ids[id] != exists || (antigravityLastConversation(dest, cwd) == id) != exists {
			t.Fatalf("store exists %v: imported %v, %v", exists, ids, err)
		}
	}
}

// The catalog lists the families a target pairs with an effort: from agy's model option when it sends
// one (an API key's eight families), and otherwise folded from its per-effort models list (a free
// sign-in's one family). Both replies are the shapes agy 1.5.24 sent on 2026-12-05.
func TestAntigravityModelCatalogListsFamilies(t *testing.T) {
	parse := antigravityAgent{}.ModelCatalog().ParseACP
	ids := func(models []Model) []string {
		var out []string
		for _, model := range models {
			out = append(out, model.ID)
		}
		return out
	}
	apiKey := `{"sessionId":"s","models":{"currentModelId":"gemini-3.1-pro-low","availableModels":[{"modelId":"gemini-3.8-flash-high"},{"modelId":"gemini-3.8-flash-low"},{"modelId":"gemini-3.1-pro-low"}]},` +
		`"configOptions":[{"id":"model","type":"select","currentValue":"gemini-3.1-pro","options":[{"value":"gemini-3.8-flash","name":"Gemini 3.8 Flash"},{"value":"gemini-3.1-pro","name":"Gemini 3.1 Pro"}]},` +
		`{"id":"thought_level","type":"select","currentValue":"low","options":[{"value":"low"},{"value":"high"}]}]}`
	if got := ids(parse(json.RawMessage(apiKey))); !slices.Equal(got, []string{"gemini-3.8-flash", "gemini-3.1-pro"}) {
		t.Errorf("API-key catalog = %v, want the model option's families", got)
	}
	signIn := `{"sessionId":"s","models":{"currentModelId":"gemini-4-hydrogen-high","availableModels":[{"modelId":"gemini-4-hydrogen-high","name":"Gemini 4 Hydrogen (High)"},` +
		`{"modelId":"gemini-4-hydrogen-xhigh"},{"modelId":"gemini-4-hydrogen-medium"},{"modelId":"gemini-4-hydrogen-low"}]},` +
		`"configOptions":[{"id":"thought_level","type":"select","currentValue":"high","options":[{"value":"low"},{"value":"high"}]}]}`
	if got := ids(parse(json.RawMessage(signIn))); !slices.Equal(got, []string{"gemini-4-hydrogen"}) {
		t.Errorf("sign-in catalog = %v, want the one family", got)
	}
	if got := parse(json.RawMessage(`{"models":`)); len(got) != 0 {
		t.Errorf("a broken reply lists %v", got)
	}
}
