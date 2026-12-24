package skills

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

const sha = "4f2a91c04f2a91c04f2a91c04f2a91c04f2a91c0"

func TestTextKeepsWhatItDoesNotEdit(t *testing.T) {
	const doc = "---\r\nname: release\r\ndescription: Cut a release\r\nallowed-tools: Bash(git *)\r\n---\r\n\r\n# Release\r\n"
	files := Files{Main: {Data: []byte(doc)}}
	when, body, err := files.Text()
	if err != nil || when != "Cut a release" || body != "# Release\n" {
		t.Fatalf("text = %q, %q, %v", when, body, err)
	}
	if err := files.SetText("release", when, body); err != nil || string(files[Main].Data) != doc {
		t.Fatalf("an unchanged save rewrote the file: %v, %q", err, files[Main].Data)
	}
	if err := files.SetText("release", "Tag: a \"release\" #1", "---\nnot settings\n---\n"); err != nil {
		t.Fatal(err)
	}
	when, body, err = files.Text()
	if err != nil || when != `Tag: a "release" #1` || body != "---\nnot settings\n---\n" || !strings.Contains(string(files[Main].Data), "allowed-tools: Bash(git *)") {
		t.Fatalf("changed = %q, %q, %v in %s", when, body, err, files[Main].Data)
	}
	for _, text := range [][2]string{{"", "x"}, {"x", " \n"}, {strings.Repeat("x", 1025), "x"}} {
		if err := (Files{}).SetText("a", text[0], text[1]); err == nil {
			t.Fatalf("accepted %q", text)
		}
	}
	broken := Files{Main: {Data: []byte("---\n[\n---\nbody")}}
	if _, _, err := broken.Text(); err == nil {
		t.Fatal("read settings that are not YAML")
	}
	if when, body, err := (Files{Main: {Data: []byte("only text")}}).Text(); when != "" || body != "only text" || err != nil {
		t.Fatalf("no settings = %q, %q, %v", when, body, err)
	}
}

func TestCheckRefusesPathsOutsideTheSkill(t *testing.T) {
	good := Files{Main: {}, "scripts/run.sh": {}, "notes.md": {}}
	if err := good.Check(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../x", "/x", "a/../x", "a//b", "x\ny", `a\b`, "C:x", "", ".", "a/b/c/d/e/f/g/h/i", "NOTES.md", "notes.md/x", "Scripts/other", "\u202egnp"} {
		files := Files{Main: {}, "scripts/run.sh": {}, "notes.md": {}, name: {}}
		if err := files.Check(); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if (Files{"a": {}}).Check() == nil || (Files{Main: {Data: make([]byte, maxFileBytes+1)}}).Check() == nil {
		t.Error("accepted a skill with no SKILL.md, or a file that is too large")
	}
	if good.Digest() == (Files{Main: {}, "scripts/run.sh": {Executable: true}, "notes.md": {}}).Digest() {
		t.Error("the digest misses whether a file can run")
	}
	if !good.Script("scripts/run.sh") || good.Script("notes.md") || !(Files{"x": {Data: []byte("#!/bin/sh")}}).Script("x") {
		t.Error("scripts are told apart wrongly")
	}
}

type web func(address, accept string) (int, []byte)

func (w web) RoundTrip(r *http.Request) (*http.Response, error) {
	code, body := w(r.URL.String(), r.Header.Get("Accept"))
	header := http.Header{}
	if code == http.StatusFound {
		header.Set("Location", string(body))
	}
	return &http.Response{StatusCode: code, Header: header, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
}

func archiveOf(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var out bytes.Buffer
	zip := gzip.NewWriter(&out)
	w := tar.NewWriter(zip)
	for _, h := range headers {
		body := h.PAXRecords["body"]
		h.PAXRecords, h.Size, h.Name = nil, int64(len(body)), "skills-4f2a91c/"+h.Name
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	_, _ = w.Close(), zip.Close()
	return out.Bytes()
}

func file(name, body string, mode int64) tar.Header {
	return tar.Header{Name: name, Mode: mode, PAXRecords: map[string]string{"body": body}}
}

func TestFetchFromGitHub(t *testing.T) {
	data := archiveOf(t,
		file("README.md", "x", 0o644),
		file("skills/release/SKILL.md", "---\ndescription: Cut a release\n---\nDo it", 0o644),
		file("skills/release/scripts/tag", "#!/bin/sh", 0o755),
		file("skills/review/SKILL.md", "# Review", 0o644),
		tar.Header{Name: "skills/review/secret", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		file("other/SKILL.md", "# Other", 0o644),
	)
	var asked []string
	Transport = web(func(address, accept string) (int, []byte) {
		asked = append(asked, address)
		switch address {
		case "https://api.github.com/repos/acme/skills/commits/feature/x":
			if accept == "application/vnd.github.sha" {
				return 200, []byte(sha)
			}
		case "https://codeload.github.com/acme/skills/tar.gz/" + sha:
			return 200, data
		}
		return 404, nil
	})
	t.Cleanup(func() { Transport = nil })
	const address = "https://github.com/acme/skills/tree/feature/x/skills"
	got, err := Fetch(context.Background(), address)
	if err != nil || got.Commit != sha || len(got.Skills) != 2 {
		t.Fatalf("fetched %+v, %v after %v", got, err, asked)
	}
	release, review := got.Skills[0], got.Skills[1]
	if release.Path != "skills/release" || release.Name != "release" || release.When != "Cut a release" || release.Err != nil || len(release.Files) != 2 || !release.Files["scripts/tag"].Executable {
		t.Fatalf("release = %+v", release)
	}
	if review.Err == nil {
		t.Fatal("a skill with a link can be imported")
	}
	again, err := FetchAt(context.Background(), address, sha, []string{"skills/release"})
	if err != nil || len(again.Skills) != 1 || again.Skills[0].Files.Digest() != release.Files.Digest() {
		t.Fatalf("again = %+v, %v", again, err)
	}
	if Site(address) != "github.com/acme/skills" || Link(address, sha, "skills/release") != "https://github.com/acme/skills/tree/"+sha+"/skills/release" {
		t.Fatalf("site %q, link %q", Site(address), Link(address, sha, "skills/release"))
	}
	if _, err := Fetch(context.Background(), "https://github.com/acme/gone"); err == nil || !strings.Contains(err.Error(), "no public repository") {
		t.Fatalf("a missing repository = %v", err)
	}
	if _, err := FetchAt(context.Background(), address, "main", nil); err == nil {
		t.Fatal("a branch passed for a version")
	}
}

func TestASkillInsideASkillImportsAsShown(t *testing.T) {
	data := archiveOf(t, file("SKILL.md", "# All", 0o644), file("a.md", "x", 0o644), file("skills/a/SKILL.md", "# A", 0o644), file("skills/a/b.md", "x", 0o644))
	Transport = web(func(address, _ string) (int, []byte) {
		if strings.Contains(address, "/commits/") {
			return 200, []byte(sha)
		}
		return 200, data
	})
	t.Cleanup(func() { Transport = nil })
	const address = "https://github.com/acme/skills"
	shown, err := Fetch(context.Background(), address)
	if err != nil || len(shown.Skills) != 2 || len(shown.Skills[0].Files) != 2 {
		t.Fatalf("shown = %+v, %v", shown, err)
	}
	for _, one := range shown.Skills {
		again, err := FetchAt(context.Background(), address, sha, []string{one.Path})
		if err != nil || len(again.Skills) != 1 || again.Skills[0].Files.Digest() != one.Files.Digest() {
			t.Fatalf("%q again = %+v, %v", one.Path, again, err)
		}
	}
	late, cancel := context.WithCancel(context.Background())
	cancel()
	if err := unpack(late, data, func(string, *tar.Header, io.Reader) error { return nil }); err == nil {
		t.Fatal("unpacking went on past its time")
	}
}

func TestHiddenText(t *testing.T) {
	for text, want := range map[string]bool{"plain\ttext\r\n": false, "\ufeffmarked": false, "👩\u200d💻": false, "a\u200bb": true, "a\u202eb": true, "a\U000e0041b": true, "a\x1bb": true} {
		if got := (Files{Main: {Data: []byte(text)}}).Hidden(Main); got != want {
			t.Errorf("Hidden(%q) = %v", text, got)
		}
	}
	if _, plain := (Files{"x": {Data: []byte{0xff}}}).Plain("x"); plain {
		t.Error("a binary file passed for text")
	}
}

func TestFetchOneFile(t *testing.T) {
	Transport = web(func(address, _ string) (int, []byte) {
		switch address {
		case "https://example.com/tools/lint/SKILL.md":
			return 200, []byte("---\ndescription: Lint\n---\nRun it")
		case "https://example.com/away/SKILL.md":
			return http.StatusFound, []byte("http://127.0.0.1/SKILL.md")
		}
		return 500, nil
	})
	t.Cleanup(func() { Transport = nil })
	got, err := Fetch(context.Background(), "https://example.com/tools/lint/SKILL.md")
	if err != nil || got.Commit != "" || len(got.Skills) != 1 || got.Skills[0].Name != "lint" || got.Skills[0].When != "Lint" {
		t.Fatalf("fetched %+v, %v", got, err)
	}
	for _, address := range []string{"https://example.com/away/SKILL.md", "https://example.com/x/SKILL.md", "http://example.com/SKILL.md", "https://example.com/", "https://u:p@example.com/SKILL.md",
		"https://github.com/acme", "https://github.com/acme/skills/issues/1", "https://github.com/acme/../x", "file:///etc/SKILL.md"} {
		if _, err := Fetch(context.Background(), address); err == nil {
			t.Errorf("fetched %s", address)
		}
	}
}
