package scaffold

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// Projects that pin their tools for mise, nvm, nodenv or corepack get the same offer as a
// .tool-versions line, because the box installs nothing from those files.
func TestToolchainsReadOtherVersionFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		want  []string // each Toolchain as "name: pins", then what the files say
	}{
		"nvmrc, exact":              {map[string]string{"package.json": "{}", ".nvmrc": "v20.11.1\n"}, []string{"Node.js 20.11.1: nodejs 20.11.1 (.nvmrc nodejs 20.11.1)"}},
		"nvmrc, a release line":     {map[string]string{".nvmrc": "# nvm\n20\n"}, []string{"Node.js 20: nodejs <version> (.nvmrc nodejs 20)"}},
		"nvmrc, a codename":         {map[string]string{".nvmrc": "lts/iron"}, []string{"Node.js lts/iron: nodejs <version> (.nvmrc nodejs lts/iron)"}},
		"nvmrc, any current one":    {map[string]string{".nvmrc": "lts/*\n"}, nil},
		"nvmrc, the box's own line": {map[string]string{".nvmrc": "v" + BoxNodeMajor + ".1.0\n"}, nil},
		"node-version":              {map[string]string{".node-version": "22.11.0\r\n"}, []string{"Node.js 22.11.0: nodejs 22.11.0 (.node-version nodejs 22.11.0)"}},
		"nvmrc goes first":          {map[string]string{".nvmrc": "20.11.1", "mise.toml": "[tools]\nnode = \"22.11.0\"\n"}, []string{"Node.js 20.11.1: nodejs 20.11.1 (.nvmrc nodejs 20.11.1)"}},
		"a hostile version":         {map[string]string{".nvmrc": "20.11.1\x1b[31m\n"}, nil},
		"already pinned":            {map[string]string{".nvmrc": "20.11.1", ".tool-versions": "nodejs 20.11.1\n"}, nil},
		"the box's own by choice":   {map[string]string{".nvmrc": "20.11.1", ".tool-versions": "nodejs system\n"}, nil},
		"mise": {map[string]string{"mise.toml": "min_version = '2026.1.1'\n[tools]\ngo = \"1.26.5\"\nnode = '20.11.1'\npython = \"3.12\"\n[env]\nA = \"{{ x }}\"\n"},
			[]string{"Go: golang 1.26.5 (mise.toml golang 1.26.5)", "Python: python <version> (mise.toml python 3.12)", "Node.js 20.11.1: nodejs 20.11.1 (mise.toml nodejs 20.11.1)"}},
		"mise goes before go.mod":    {map[string]string{"go.mod": "module x\ngo 1.21\n", ".mise.toml": "[tools]\n\"core:go\" = \"1.26.5\"\n"}, []string{"Go: golang 1.26.5 (.mise.toml golang 1.26.5)"}},
		"go.mod where mise is loose": {map[string]string{"go.mod": "module x\ngo 1.26.1\n", "mise.toml": "[tools]\ngo = \"1.26\"\n"}, []string{"Go: golang 1.26.1 (mise.toml golang 1.26)"}},
		"mise lists several":         {map[string]string{"mise.toml": "[tools]\npython = [\"3.12.4\", \"3.11.9\"]\n"}, []string{"Python: python <version> (mise.toml python )"}},
		"an Elixir build":            {map[string]string{"mix.exs": "", "mise.toml": "[tools]\nelixir = \"1.19.4-otp-28\"\nerlang = \"28.1\"\n"}, []string{"Elixir: erlang <version>, elixir 1.19.4-otp-28 (mise.toml erlang 28.1) (mise.toml elixir 1.19.4-otp-28)"}},
		"pnpm": {map[string]string{"package.json": `{"packageManager":"pnpm@9.15.0+sha512.76e2379760a4328ec4415815bcd6628dee727af3779aaa4c914e3944156c4299921a89f976381ee107d41f12cfa4b66681ca9c718f0668fa0831ed4c6d8ba56c"}`, "pnpm-lock.yaml": ""},
			[]string{"pnpm: pnpm 9.15.0 (package.json pnpm 9.15.0)"}},
		"Yarn":                    {map[string]string{"package.json": `{"packageManager":"yarn@4.5.3"}`}, []string{"Yarn: yarn 4.5.3 (package.json yarn 4.5.3)"}},
		"a lock file alone":       {map[string]string{"package.json": "{}", "yarn.lock": ""}, []string{"Yarn: yarn <version>"}},
		"Bun":                     {map[string]string{"package.json": `{"packageManager":"bun@1.3.2"}`, "bun.lock": ""}, []string{"Bun: bun 1.3.2 (package.json bun 1.3.2)"}},
		"Bun's older lock file":   {map[string]string{"package.json": "{}", "bun.lockb": ""}, []string{"Bun: bun <version>"}},
		"mise in its own folder":  {map[string]string{"mise/config.toml": "[tools]\nnode = \"20.11.1\"\n"}, []string{"Node.js 20.11.1: nodejs 20.11.1 (mise/config.toml nodejs 20.11.1)"}},
		"mise in a hidden folder": {map[string]string{".mise/config.toml": "[tools]\nnode = \"20.11.1\"\n"}, []string{"Node.js 20.11.1: nodejs 20.11.1 (.mise/config.toml nodejs 20.11.1)"}},
		"mise in .config":         {map[string]string{"mise": "a script", ".config/mise.toml": "[tools]\nbun = \"1.3.2\"\n"}, []string{"Bun: bun 1.3.2 (.config/mise.toml bun 1.3.2)"}},
		"mise files together": {map[string]string{"mise.toml": "[tools]\nnode = \"20.11.1\"\n", ".config/mise.toml": "[tools]\nnode = \"22.12.0\"\nbun = \"1.3.2\"\n", ".config/mise/config.toml": "[tools]\nbun = \"1.2.0\"\n"},
			[]string{"Node.js 20.11.1: nodejs 20.11.1 (mise.toml nodejs 20.11.1)", "Bun: bun 1.3.2 (.config/mise.toml bun 1.3.2)"}},
		"mise without tools at the root": {map[string]string{"mise.toml": "[env]\nA = \"b\"\n", ".config/mise/config.toml": "[tools]\nbun = \"1.3.2\"\n"}, []string{"Bun: bun 1.3.2 (.config/mise/config.toml bun 1.3.2)"}},
		"the hidden mise file first":     {map[string]string{"mise.toml": "[tools]\nbun = \"1.2.0\"\n", ".mise.toml": "[tools]\nbun = \"1.3.2\"\n"}, []string{"Bun: bun 1.3.2 (.mise.toml bun 1.3.2)"}},
		"a mise file that cannot be read": {map[string]string{"mise.toml": "[tools]\nnode = \"20.11.1\"\n", "mise/config.toml": "[tools\n", ".config/mise.toml": "[tools]\nbun = \"1.3.2\"\n"},
			[]string{"Node.js 20.11.1: nodejs 20.11.1 (mise.toml nodejs 20.11.1)"}},
		"mise fragments": {map[string]string{"mise/config.toml": "[tools]\nnode = \"20.11.1\"\n", "mise/conf.d/a.toml": "[tools]\nnode = \"22.12.0\"\nbun = \"1.1.0\"\npnpm = \"9.1.0\"\n", "mise/conf.d/b.toml": "[tools]\nbun = \"1.2.0\"\npnpm = \"9.2.0\"\n",
			"mise/conf.d/a/mise.toml": "[tools]\nbun = \"1.3.2\"\n", "mise/conf.d/.c.toml": "[tools]\npnpm = \"9.3.0\"\n", "mise/conf.d/README.md": "x", ".mise/config.toml": "[tools]\npnpm = \"9.4.0\"\n"},
			[]string{"Node.js 20.11.1: nodejs 20.11.1 (mise/config.toml nodejs 20.11.1)", "pnpm: pnpm 9.2.0 (mise/conf.d/b.toml pnpm 9.2.0)", "Bun: bun 1.3.2 (mise/conf.d/a/mise.toml bun 1.3.2)"}},
		"mise fragments in .mise":      {map[string]string{".mise/conf.d/bun.toml": "[tools]\nbun = \"1.3.2\"\n"}, []string{"Bun: bun 1.3.2 (.mise/conf.d/bun.toml bun 1.3.2)"}},
		"mise fragments in .config":    {map[string]string{".config/mise/conf.d/bun.toml": "[tools]\nbun = \"1.3.2\"\n"}, []string{"Bun: bun 1.3.2 (.config/mise/conf.d/bun.toml bun 1.3.2)"}},
		"conf.d is a file":             {map[string]string{"mise/conf.d": "x", ".config/mise.toml": "[tools]\nbun = \"1.3.2\"\n"}, []string{"Bun: bun 1.3.2 (.config/mise.toml bun 1.3.2)"}},
		"npm":                          {map[string]string{"package.json": `{"packageManager":"npm@11.0.0"}`, "package-lock.json": ""}, nil},
		"a package manager to pin":     {map[string]string{"package.json": `{"packageManager":"pnpm@9.15.0; touch x"}`}, nil},
		"pnpm on the person's machine": {map[string]string{"pnpm-lock.yaml": "", ".tool-versions": "pnpm system\n"}, []string{"pnpm: pnpm <version> [pnpm system]"}},
	} {
		dir := t.TempDir()
		for file, body := range tc.files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		var got []string
		for _, tc := range Toolchains(dir, DetectStacks(dir)) {
			line := tc.Name + ": " + strings.Join(tc.Pins, ", ")
			for _, v := range tc.Named {
				line += " (" + v.File + " " + v.Tool + " " + v.Version + ")"
			}
			if len(tc.Lines) > 0 {
				line += " [" + strings.Join(tc.Lines, ", ") + "]"
			}
			got = append(got, line)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tc.want)
		}
	}
}

// What setup cannot offer as a pin is listed: tools it knows no asdf plugin for, and a file it could
// not read.
func TestMiseLeftovers(t *testing.T) {
	for name, tc := range map[string]struct {
		mise, toolVersions string
		tools              []string
		unreadable         string
	}{
		"no file":        {},
		"all offered":    {mise: "[tools]\ngo = \"1.26.5\"\nnode = \"20.11.1\"\n"},
		"others":         {mise: "[tools]\ngo = \"1.26.5\"\n\"npm:prettier\" = \"3\"\nkubectl = \"1.30.0\"\njq = \"1.7\"\n", toolVersions: "kubectl 1.30.0\n", tools: []string{"jq", "npm:prettier"}},
		"two nodes":      {mise: "[tools]\nnode = [\"20\", \"22\"]\n", tools: []string{"nodejs"}},
		"no tools table": {mise: "[env]\nA = \"b\"\n"},
		"not TOML":       {mise: "[tools\n", unreadable: "mise.toml"},
		"another shape":  {mise: "tools = 3\n", unreadable: "mise.toml"},
	} {
		dir := t.TempDir()
		for file, body := range map[string]string{"mise.toml": tc.mise, ".tool-versions": tc.toolVersions} {
			if body != "" {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, tools, unreadable := MiseLeftovers(dir, Toolchains(dir, DetectStacks(dir))); !slices.Equal(tools, tc.tools) || unreadable != tc.unreadable {
			t.Errorf("%s: leftovers %q, unreadable %q, want %q, %q", name, tools, unreadable, tc.tools, tc.unreadable)
		}
	}
}

// A box can write mise's folder of fragments. One it fills, or puts a FIFO in, is reported and never
// waited on.
func TestMiseFragmentsABoxWrote(t *testing.T) {
	full := t.TempDir()
	for i := range maxMiseFragments + 1 {
		write(t, full, fmt.Sprintf("mise/conf.d/%03d.toml", i), "")
	}
	if _, tools, unreadable := MiseLeftovers(full, nil); len(tools) != 0 || unreadable != "mise/conf.d" {
		t.Errorf("a full folder: leftovers %q, unreadable %q", tools, unreadable)
	}
	pipe := t.TempDir()
	write(t, pipe, "mise/conf.d/a.toml", "[tools]\njq = \"1.7\"\n")
	if err := syscall.Mkfifo(filepath.Join(pipe, "mise/conf.d/b.toml"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, tools, unreadable := MiseLeftovers(pipe, nil); len(tools) != 0 || unreadable != "mise/conf.d/b.toml" {
		t.Errorf("a FIFO: leftovers %q, unreadable %q", tools, unreadable)
	}
	folder := t.TempDir()
	write(t, folder, "mise/config.toml", "[tools]\njq = \"1.7\"\n")
	if err := syscall.Mkfifo(filepath.Join(folder, "mise/conf.d"), 0o644); err != nil {
		t.Fatal(err)
	}
	if files, tools, unreadable := MiseLeftovers(folder, nil); !slices.Equal(files, []string{"mise/config.toml"}) || !slices.Equal(tools, []string{"jq"}) || unreadable != "" {
		t.Errorf("a FIFO as the folder: files %q, leftovers %q, unreadable %q", files, tools, unreadable)
	}
}

// A Node.js version file that says something co:op cannot place is reported, unless .tool-versions
// decides the version. A name for a current release is not: the box has one.
func TestUnknownNodeVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"a range":           {map[string]string{".nvmrc": ">=18 <21\n"}, ".nvmrc >=18 <21"},
		"node-version":      {map[string]string{".node-version": "^20\n"}, ".node-version ^20"},
		"long":              {map[string]string{".nvmrc": strings.Repeat("x", 100)}, ".nvmrc " + strings.Repeat("x", 64) + "…"},
		"current":           {map[string]string{".nvmrc": "lts/*\n", ".node-version": "^20\n"}, ""},
		"a version":         {map[string]string{".nvmrc": "v20\n"}, ""},
		"decided elsewhere": {map[string]string{".nvmrc": ">=18\n", ".tool-versions": "node 20.11.1\n"}, ""},
		"no file":           {nil, ""},
	} {
		dir := t.TempDir()
		for file, body := range tc.files {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got := UnknownNodeVersion(dir)
		if s := strings.TrimSpace(got.File + " " + got.Version); s != tc.want {
			t.Errorf("%s: %q, want %q", name, s, tc.want)
		}
	}
}

// Below the root, the box runs one Node.js whatever a folder's .nvmrc says.
func TestNestedNodeVersions(t *testing.T) {
	repo := t.TempDir()
	write := func(file, body string) {
		t.Helper()
		path := filepath.Join(repo, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".nvmrc", "18\n") // the root's own is nodeVersion's to offer
	write("api/.node-version", "v20.11.1\n")
	write("box/.nvmrc", BoxNodeMajor+".1.0\n")
	write("decided/.nvmrc", "18\n")
	write("decided/.tool-versions", "node 18.20.0\n")
	write("range/.nvmrc", ">=18\n")
	write("web/.nvmrc", "20\n")
	write("web/node_modules/x/.nvmrc", "4\n")
	write("old/.nvmrc", "lts/iron\n")
	folders, err := SurveyFolders(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		toolVersions, box string
		offered           []Toolchain
		want              []string
	}{
		{"", BoxNodeMajor, nil, []string{"api/.node-version 20.11.1", "old/.nvmrc lts/iron", "web/.nvmrc 20"}},
		{"node 20.11.1 18.20.0\n", "20.11.1", nil, []string{"box/.nvmrc " + BoxNodeMajor + ".1.0"}},
		{"", "20.11.1", []Toolchain{{Pins: []string{"nodejs 20.11.1"}}}, []string{"box/.nvmrc " + BoxNodeMajor + ".1.0"}},
	} {
		write(".tool-versions", tc.toolVersions)
		nested, box, unread := NestedNodeVersions(repo, folders.NodeVersions, tc.offered, 8)
		var got []string
		for _, v := range nested {
			got = append(got, v.File+" "+v.Version)
		}
		if !slices.Equal(got, tc.want) || box != tc.box || unread != 0 {
			t.Errorf("with %q and %v: %q on %s and %d unread, want %q on %s", tc.toolVersions, tc.offered, got, box, unread, tc.want, tc.box)
		}
	}
}

// A box can make any number of these files too, so co:op stops as it does among nested .tool-versions.
func TestNestedNodeVersionsStops(t *testing.T) {
	repo := t.TempDir()
	var files []string
	for i := range maxNestedRead + 3 {
		files = append(files, fmt.Sprintf("m%03d/.nvmrc", i))
		write(t, repo, files[i], "20\n")
	}
	if nested, _, unread := NestedNodeVersions(repo, files, nil, 8); len(nested) != 8 || unread != len(files)-8 {
		t.Errorf("%d listed, %d unread, want 8 and %d", len(nested), unread, len(files)-8)
	}
	write(t, repo, ".tool-versions", "nodejs 20.11.1\n")
	if nested, _, unread := NestedNodeVersions(repo, files, nil, 8); len(nested) != 0 || unread != 3 {
		t.Errorf("nothing to list: %d listed, %d unread, want 0 and 3", len(nested), unread)
	}
}

// co:op reads .tool-versions as the box build does, so it never counts a tool the build installs under
// another name, or not at all: only the ASCII letters have a lower case, and only a space or a tab
// separates words.
func TestToolVersionsReadAsTheBoxBuildReadsThem(t *testing.T) {
	for name, body := range map[string]string{
		"a no-break space":          "golang\u00a01.26.5\nruby 3.3.6\n",
		"a wide space in a version": "golang 1.26.5\u20031.25.1\n",
		"the Kelvin sign":           "\u212aubectl 1.30.0\n",
		"a form feed":               "golang\f 1.26.5\v\r\n",
		"tabs":                      "\tGo\t1.26.5\t \n",
		"two spellings":             "Node 20.11.1\nruby 3.3.6\nnode 22.1.0 20.11.1\nnodejs system\n",
	} {
		t.Run(name, func(t *testing.T) {
			out, home, err := runAsdfInstall(t, body)
			if err != nil {
				t.Fatalf("install step: %v\n%s", err, out)
			}
			data, err := os.ReadFile(filepath.Join(home, ".tool-versions"))
			if err != nil {
				t.Fatal(err)
			}
			built := map[string]bool{}
			for line := range strings.Lines(string(data)) {
				tool, versions, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
				for _, v := range strings.Split(versions, " ") {
					built[tool+" "+v] = true
				}
			}
			counted := map[string]bool{}
			for _, v := range installedVersions([]byte(body)) {
				counted[v] = true
			}
			if !maps.Equal(counted, built) {
				t.Errorf("co:op counts %v, the build installs %v", counted, built)
			}
		})
	}
}

// mise accepts part of a version and picks a release; the asdf plugins that need the whole one fail the
// box build. A tool that numbers its releases x.y, or an older Go, is left alone.
func TestShortVersions(t *testing.T) {
	repo := t.TempDir()
	body := "python 3.12 3.11.9 # two\r\nnode 20\ngo 1.26 1.20 1.25.1\nterraform 1\nerlang 28.1\ngradle 8.10\nrust 1.83\nnodejs system latest latest:22\npnpm\n"
	if err := os.WriteFile(filepath.Join(repo, ".tool-versions"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range ShortVersions(repo) {
		got = append(got, v.Tool+" "+v.Version)
	}
	if want := []string{"python 3.12", "node 20", "go 1.26", "terraform 1"}; !slices.Equal(got, want) {
		t.Errorf("short versions = %q, want %q", got, want)
	}
}

// The box installs the root .tool-versions alone, and in a folder with its own file asdf wants the
// version that file names, so each version the root lacks is listed.
func TestNestedToolVersions(t *testing.T) {
	repo := t.TempDir()
	for file, body := range map[string]string{
		".tool-versions":                       "golang 1.26.5 1.24.0\n",
		"go.mod":                               "module x\n",
		".ruby-version":                        "3.3.6",
		"Gemfile":                              "",
		"backend/.tool-versions":               "go 1.25.1 # old\ngolang 1.25.1\npython system\n",
		"backend/tools/.tool-versions":         "golang 1.24.0\nruby 3.3.6\n",
		"web/.tool-versions":                   "nodejs 20.11.1\r\nyarn 4.5.3\r\n",
		"web/node_modules/x/.tool-versions":    "nodejs 4.0.0\n",
		"web/.cache/.tool-versions":            "nodejs 4.0.0\n",
		"folder/.tool-versions/not-a-file.txt": "",
	} {
		path := filepath.Join(repo, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../.tool-versions", filepath.Join(repo, "folder", "link")); err != nil {
		t.Fatal(err)
	}
	folders, err := SurveyFolders(repo)
	if err != nil || !slices.Equal(folders.ToolVersions, []string{"backend/.tool-versions", "backend/tools/.tool-versions", "web/.tool-versions"}) {
		t.Fatalf("SurveyFolders = %+v, %v", folders, err)
	}
	var got []string
	nested, unread := NestedToolVersions(repo, folders.ToolVersions, Toolchains(repo, DetectStacks(repo)), 2)
	for _, n := range nested {
		got = append(got, n.File+": "+strings.Join(n.Versions, ", "))
	}
	if want := []string{"backend/.tool-versions: golang 1.25.1", "web/.tool-versions: nodejs 20.11.1, yarn 4.5.3"}; !slices.Equal(got, want) || unread != 0 {
		t.Errorf("nested versions = %q and %d unread, want %q", got, unread, want)
	}
}

// A box can make any number of nested files, so co:op reads no more than it shows, and stops among
// files with nothing to show too.
func TestNestedToolVersionsStops(t *testing.T) {
	repo := t.TempDir()
	write(t, repo, ".tool-versions", "golang 1.26.5\n")
	var files []string
	for i := range maxNestedRead + 3 {
		files = append(files, fmt.Sprintf("m%03d/.tool-versions", i))
		write(t, repo, files[i], "golang 1.25.1\n")
	}
	if nested, unread := NestedToolVersions(repo, files, nil, 8); len(nested) != 8 || unread != len(files)-8 {
		t.Errorf("%d listed, %d unread, want 8 and %d", len(nested), unread, len(files)-8)
	}
	write(t, repo, ".tool-versions", "golang 1.26.5 1.25.1\n")
	if nested, unread := NestedToolVersions(repo, files, nil, 8); len(nested) != 0 || unread != 3 {
		t.Errorf("nothing to list: %d listed, %d unread, want 0 and 3", len(nested), unread)
	}
}
