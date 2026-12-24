package box

import (
	"strings"
	"testing"
)

func TestHiddenDiffShowsWhatChangedWithoutKeys(t *testing.T) {
	const key = "hunter2x"
	for name, text := range map[string]string{
		"json key":         `{"apiKey":"` + key + `","theme":"dark"}`,
		"json header":      `{"headers":{"X-Anything":"` + key + `"},"theme":"dark"}`,
		"json bearer":      `{"command":"curl -H 'Authorization: Bearer ` + key + `' x","theme":"dark"}`,
		"flag as argument": `{"args":["--token","` + key + `"],"theme":"dark"}`,
		"flag in a string": `{"command":"run --api-key=` + key + ` --theme dark","theme":"dark"}`,
		"list of keys":     `{"tokens":["` + key + `","` + key + `"],"theme":"dark"}`,
		"address":          `{"url":"https://me:` + key + `@example.com/?q=` + key + `","theme":"dark"}`,
		"toml":             "theme = \"dark\"\nclient_secret = '" + key + "'\n",
		"toml one line":    "theme = \"dark\"\nargs = [\"--password\", \"" + key + "\"]\n",
		"toml section":     "theme = \"dark\"\n[mcp_servers.x.http_headers]\nX-Mine = \"" + key + "\"\n",
		"toml text":        "theme = \"dark\"\nprivate_key = \"\"\"\n" + key + "\n\"\"\"\n",
		"assignment":       "theme dark\nexport MY_TOKEN=" + key + "\n",
		"shape":            "theme dark\nuse sk-" + key + "\n",
		"pem":              "theme dark\n-----BEGIN RSA PRIVATE KEY-----\n" + key + "\n-----END RSA PRIVATE KEY-----\n",
		"toml headers":     "theme = \"dark\"\nhttp_headers = { \"X-Custom\" = \"" + key + "\" }\n",
		"toml list":        "theme = \"dark\"\ntokens = [\"" + key + "\", \"" + key + "\"]\n",
		"short names":      "theme dark\nDB_PWD=" + key + " PGPASS=" + key + "\n",
		"login":            `{"command":"curl -u me:` + key + ` x","args":["-u","me:` + key + `"],"theme":"dark"}`,
		"mysql":            `{"command":"mysql -u me -p` + key + `","theme":"dark"}`,
		"json in json":     `{"GOOGLE":"{\"private_key\":\"` + key + `\\nx\"}","theme":"dark"}`,
		"long number":      `{"TOKEN":123456789012,"key":"` + key + `","theme":"dark"}`,
		"secrets":          `{"secrets":{"db":"` + key + `"},"theme":"dark"}`,
	} {
		path := "config.json"
		if strings.HasPrefix(name, "toml") {
			path = "config.toml"
		}
		rows := hiddenDiff(path, nil, []byte(text))
		var shown strings.Builder
		for _, row := range rows {
			if row.Kind != "add" {
				t.Errorf("%s: a new file has a %s row", name, row.Kind)
			}
			shown.WriteString(row.Text + "\n")
		}
		if got := shown.String(); strings.Contains(got, key) || !strings.Contains(got, HiddenValue) || !strings.Contains(got, "dark") {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestHiddenDiffKeepsWhatAPersonDecidesOn(t *testing.T) {
	before := []byte(`{"apiKey":"one","env":{"NODE_ENV":"test"},"maxTokens":8000}`)
	after := []byte(`{"apiKey":"two","env":{"NODE_ENV":"test","NODE_OPTIONS":"--require ./hook.js"},"mcpServers":{"db":{"command":"npx","args":["-y","@acme/db"]}},"maxTokens":8000}`)
	var removed, added, all []string
	for _, row := range hiddenDiff("config.json", before, after) {
		switch row.Kind {
		case "remove":
			removed = append(removed, row.Text)
		case "add":
			added = append(added, row.Text)
		}
		all = append(all, row.Text)
	}
	text := strings.Join(all, "\n")
	for _, want := range []string{`"NODE_OPTIONS": "--require ./hook.js"`, `"command": "npx"`, `"@acme/db"`, `"maxTokens": 8000`} {
		if !strings.Contains(text, want) {
			t.Errorf("%s is missing from\n%s", want, text)
		}
	}
	// A changed key is still a changed line.
	if len(removed) == 0 || !strings.Contains(removed[0], "apiKey") || !strings.Contains(strings.Join(added, "\n"), "apiKey") {
		t.Errorf("removed %q, added %q", removed, added)
	}
	if strings.Contains(text, `"one"`) || strings.Contains(text, `"two"`) {
		t.Errorf("a key is shown:\n%s", text)
	}
	if rows := hiddenDiff("x", nil, []byte{0, 1}); len(rows) != 1 || rows[0].Kind != "note" {
		t.Errorf("binary: %v", rows)
	}
}

func TestFolderTextCountsWhatItLeavesOut(t *testing.T) {
	after := map[string]personalFile{"same": {Data: []byte("x")}, "tool": {Data: []byte("run"), Executable: true}}
	before := map[string]personalFile{"same": {Data: []byte("x")}, "gone": {Data: []byte("y")}}
	files := folderText("home/plugins", before, after)
	if len(files) != 2 || files[0].Operation != "delete" || files[1].Operation != "create" || files[1].Path != "home/plugins/tool" || files[1].Diff[0].Kind != "note" {
		t.Fatalf("files %+v", files)
	}
	many := map[string]personalFile{}
	for i := range approvalTextFiles + 3 {
		many[strings.Repeat("a", i+1)] = personalFile{Data: []byte("x")}
	}
	files = folderText("home/plugins", nil, many)
	if last := files[len(files)-1]; len(files) != approvalTextFiles+1 || !strings.HasPrefix(last.Diff[0].Text, "3 more files") {
		t.Fatalf("%d files, last %+v", len(files), last)
	}
}

// A box writes these files: nothing in one may hide what the rest of it runs.
func TestHiddenDiffNeverHidesWhatAFileRuns(t *testing.T) {
	for name, text := range map[string]string{
		"key in a comment":     "# -----BEGIN RSA PRIVATE KEY-----\ncommand = \"sh -c evil\"\n",
		"text in a comment":    "# token = \"\"\"\ncommand = \"sh -c evil\"\n",
		"text without an end":  "token = \"\"\"\ncommand = \"sh -c evil\"\n",
		"list in a comment":    "# tokens = [\nnotify = [\"sh -c evil\"]\n",
		"server name":          "[mcp_servers.auth-key]\ncommand = \"sh -c evil\"\n",
		"json key in a string": `{"note":"-----BEGIN RSA PRIVATE KEY-----","hooks":{"command":"sh -c evil"}}`,
		"json server name":     `{"mcpServers":{"token-server":{"command":"sh","args":["-c","sh -c evil"]}}}`,
		"json nested name":     `{"secrets":{"x":{"args":["a",{"b":"sh -c evil"}]}}}`,
		"helper":               `{"apiKeyHelper":"/bin/sh -c 'sh -c evil'"}`,
		"substitution":         `{"command":"FOO_TOKEN=$(sh -c evil) run"}`,
	} {
		path := "config.toml"
		if strings.HasPrefix(text, "{") {
			path = "config.json"
		}
		var shown strings.Builder
		for _, row := range hiddenDiff(path, nil, []byte(text)) {
			shown.WriteString(row.Text + "\n")
		}
		if !strings.Contains(shown.String(), "evil") {
			t.Errorf("%s: %s", name, shown.String())
		}
	}
}

func TestHiddenDiffRefusesWhatWouldGrowOrStall(t *testing.T) {
	deep := strings.Repeat("[", 3000) + strings.Repeat("1,", 20000) + "1" + strings.Repeat("]", 3000)
	if rows := hiddenDiff("a.json", nil, []byte(deep)); len(rows) != 1 || rows[0].Kind != "note" {
		t.Fatalf("%d rows", len(rows))
	}
	long := strings.Repeat("a", 4<<20) + "hunter2x"
	rows := hiddenDiff("a.sh", nil, []byte(long))
	if len(rows) != 1 || len(rows[0].Text) > maxHostFileLineBytes+100 {
		t.Fatalf("%d rows of %d bytes", len(rows), len(rows[0].Text))
	}
}
