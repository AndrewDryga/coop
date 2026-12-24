package skills

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

const (
	fetchTimeout  = time.Minute
	maxArchive    = 64 << 20
	maxUnpacked   = 1 << 30
	maxFound      = 200
	maxFoundBytes = 64 << 20
)

// Transport is replaced by tests; nil is Go's own.
var Transport http.RoundTripper

// Found is one skill at an address.
type Found struct {
	Path  string // its folder in the repository, "" for the root or a single file
	Name  string
	When  string
	Files Files
	Err   error // why it cannot be imported
}

// Fetched is what an address held at one exact version.
type Fetched struct {
	Address string
	Commit  string // "" for a single file outside GitHub: the files' digest is its version
	Skills  []Found
}

type place struct {
	file        string // a SKILL.md outside GitHub
	owner, repo string
	rest        []string // what follows /tree/ or /blob/: a branch, tag or commit, then a folder
}

var errAddress = errors.New("use the https address of a public GitHub repository or folder, or of a " + Main + " file")

func parse(address string) (place, error) {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || len(address) > 2000 {
		return place{}, errAddress
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if slices.ContainsFunc(parts, func(p string) bool { return p == "." || p == ".." }) {
		return place{}, errAddress
	}
	switch host := strings.ToLower(u.Host); {
	case host == "raw.githubusercontent.com" && len(parts) >= 4:
		return githubPlace(parts[0], parts[1], parts[2:])
	case (host == "github.com" || host == "www.github.com") && len(parts) == 2:
		return githubPlace(parts[0], strings.TrimSuffix(parts[1], ".git"), nil)
	case (host == "github.com" || host == "www.github.com") && len(parts) >= 4 && slices.Contains([]string{"tree", "blob", "raw"}, parts[2]):
		return githubPlace(parts[0], parts[1], parts[3:])
	case host == "github.com" || host == "www.github.com" || host == "raw.githubusercontent.com":
		return place{}, errAddress
	case path.Base(u.Path) == Main:
		u.Fragment = ""
		return place{file: u.String()}, nil
	}
	return place{}, errAddress
}

func githubPlace(owner, repo string, rest []string) (place, error) {
	bad := func(s string) bool {
		return s == "" || strings.ContainsFunc(s, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.", r))
		})
	}
	if bad(owner) || bad(repo) {
		return place{}, errAddress
	}
	if len(rest) > 2 && rest[0] == "refs" && (rest[1] == "heads" || rest[1] == "tags") {
		rest = rest[2:]
	}
	if len(rest) > 1 && rest[len(rest)-1] == Main {
		rest = rest[:len(rest)-1]
	}
	return place{owner: owner, repo: repo, rest: rest}, nil
}

// Site is the address without the version and the folder, as a list shows where a skill is from.
func Site(address string) string {
	at, err := parse(address)
	if err != nil {
		return ""
	}
	if at.file != "" {
		u, _ := url.Parse(at.file)
		return u.Host
	}
	return "github.com/" + at.owner + "/" + at.repo
}

// Link is the page that shows a skill at the version it was imported from.
func Link(address, commit, folder string) string {
	at, err := parse(address)
	if err != nil {
		return ""
	}
	if at.file != "" {
		return at.file
	}
	return (&url.URL{Scheme: "https", Host: "github.com", Path: path.Join("/", at.owner, at.repo, "tree", commit, folder)}).String()
}

// Fetch lists the skills at address, as they are now.
func Fetch(ctx context.Context, address string) (Fetched, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	at, err := parse(address)
	if err != nil {
		return Fetched{}, err
	}
	if at.file != "" {
		return fetchFile(ctx, address, at.file)
	}
	commit, folder, err := at.resolve(ctx)
	if err != nil {
		return Fetched{}, err
	}
	return at.archive(ctx, address, commit, func(name string) bool {
		return folder == "" || name == folder || strings.HasPrefix(name, folder+"/")
	})
}

// FetchAt reads the skills in folders again at the version an earlier Fetch named.
func FetchAt(ctx context.Context, address, commit string, folders []string) (Fetched, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	at, err := parse(address)
	if err != nil {
		return Fetched{}, err
	}
	if at.file != "" {
		return fetchFile(ctx, address, at.file)
	}
	if !isCommit(commit) {
		return Fetched{}, errors.New("the version is not a commit")
	}
	return at.archive(ctx, address, commit, func(name string) bool { return slices.Contains(folders, name) })
}

func isCommit(s string) bool {
	raw, err := hex.DecodeString(s)
	return err == nil && (len(raw) == 20 || len(raw) == 32) && strings.ToLower(s) == s
}

func fetchFile(ctx context.Context, address, file string) (Fetched, error) {
	data, err := get(ctx, file, "", maxFileBytes)
	if err != nil {
		return Fetched{}, err
	}
	name := path.Base(path.Dir(mustPath(file)))
	return Fetched{Address: address, Skills: []Found{found("", name, Files{Main: {Data: data}})}}, nil
}

func mustPath(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return u.Path
}

// resolve turns the branch, tag or commit of the address into a commit. A branch can have slashes, so
// each longer start of the rest is tried, and what follows it is the folder.
func (at place) resolve(ctx context.Context) (commit, folder string, err error) {
	api := "https://api.github.com/repos/" + at.owner + "/" + at.repo + "/commits/"
	if len(at.rest) == 0 {
		commit, err = commitOf(ctx, api+"HEAD")
		return commit, "", err
	}
	for n := 1; n <= min(len(at.rest), 5); n++ {
		var escaped []string
		for _, part := range at.rest[:n] {
			escaped = append(escaped, url.PathEscape(part))
		}
		if commit, err = commitOf(ctx, api+strings.Join(escaped, "/")); err == nil {
			return commit, strings.Join(at.rest[n:], "/"), nil
		}
		if !errors.Is(err, errNotFound) {
			return "", "", err
		}
	}
	return "", "", err
}

var errNotFound = errors.New("GitHub has no public repository, branch or folder at this address")

func commitOf(ctx context.Context, address string) (string, error) {
	data, err := get(ctx, address, "application/vnd.github.sha", 256)
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(data))
	if !isCommit(commit) {
		return "", errors.New("GitHub's answer named no commit")
	}
	return commit, nil
}

func (at place) archive(ctx context.Context, address, commit string, want func(folder string) bool) (Fetched, error) {
	data, err := get(ctx, "https://codeload.github.com/"+at.owner+"/"+at.repo+"/tar.gz/"+commit, "", maxArchive)
	if err != nil {
		return Fetched{}, err
	}
	var folders []string
	every := map[string]bool{} // each skill's folder, wanted or not: a file belongs to the nearest
	if err := unpack(ctx, data, func(name string, _ *tar.Header, _ io.Reader) error {
		if folder := parent(name); path.Base(name) == Main && !every[folder] {
			every[folder] = true
			if want(folder) {
				folders = append(folders, folder)
			}
		}
		return nil
	}); err != nil {
		return Fetched{}, err
	}
	out := Fetched{Address: address, Commit: commit, Skills: []Found{}}
	if len(folders) == 0 {
		return out, errors.New("there is no " + Main + " at this address")
	}
	if len(folders) > maxFound {
		return out, fmt.Errorf("there are more than %d skills here; use the address of one folder", maxFound)
	}
	skills, bad := map[string]Files{}, map[string]error{}
	for _, folder := range folders {
		skills[folder] = Files{}
	}
	total := 0
	if err := unpack(ctx, data, func(name string, header *tar.Header, body io.Reader) error {
		folder := parent(name)
		for !every[folder] && folder != "" {
			folder = parent(folder)
		}
		files := skills[folder]
		inside := strings.TrimPrefix(strings.TrimPrefix(name, folder), "/")
		if files == nil || bad[folder] != nil || inside == "" || header.Typeflag == tar.TypeDir {
			return nil
		}
		if header.Typeflag != tar.TypeReg {
			bad[folder] = fmt.Errorf("%.80q is a link", inside)
			return nil
		}
		if err := checkPath(inside); err != nil {
			bad[folder] = err
			return nil
		}
		if len(files) >= maxFiles || header.Size > maxFileBytes {
			bad[folder] = fmt.Errorf("the skill has more than %d files, or one larger than 1 MiB", maxFiles)
			return nil
		}
		content, err := io.ReadAll(io.LimitReader(body, maxFileBytes+1))
		if err != nil {
			return err
		}
		if total += len(content); total > maxFoundBytes {
			return errors.New("the skills here are too large; use the address of one folder")
		}
		files[inside] = File{Data: content, Executable: header.Mode&0o111 != 0}
		return nil
	}); err != nil {
		return Fetched{}, err
	}
	for _, folder := range slices.Sorted(maps.Keys(skills)) {
		name := path.Base(folder)
		if folder == "" {
			name = at.repo
		}
		one := found(folder, name, skills[folder])
		if bad[folder] != nil {
			one.Err = bad[folder]
		}
		out.Skills = append(out.Skills, one)
	}
	return out, nil
}

// found reads what a skill says about itself. The folder's name is the skill's, as agents name it.
func found(folder, name string, files Files) Found {
	out := Found{Path: folder, Name: name, Files: files, Err: files.Check()}
	if out.Err == nil {
		out.When, _, out.Err = files.Text()
	}
	if CheckName(out.Name) != nil {
		out.Name = ""
	}
	return out
}

func parent(name string) string {
	if dir := path.Dir(name); dir != "." {
		return dir
	}
	return ""
}

// unpack walks a repository archive. GitHub puts everything in one folder, which it takes off.
func unpack(ctx context.Context, data []byte, visit func(name string, header *tar.Header, body io.Reader) error) error {
	broken := errors.New("the download from GitHub could not be read")
	unzipped, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return broken
	}
	limited := &io.LimitedReader{R: unzipped, N: maxUnpacked}
	archive := tar.NewReader(limited)
	for {
		header, err := archive.Next()
		if ctx.Err() != nil {
			return errors.New("reading the repository took too long; use a smaller one")
		}
		if limited.N <= 0 {
			return errors.New("the repository is too large; use a smaller one")
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return broken
		}
		_, name, _ := strings.Cut(path.Clean(header.Name), "/")
		if header.Typeflag == tar.TypeXGlobalHeader || name == "" {
			continue
		}
		if err := visit(name, header, archive); err != nil {
			return err
		}
	}
}

func get(ctx context.Context, address, accept string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errAddress
	}
	request.Header.Set("User-Agent", "coop")
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	client := &http.Client{Transport: Transport, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if len(via) >= 5 || next.URL.Scheme != "https" {
			return errors.New("it redirects somewhere co:op does not follow")
		}
		return nil
	}}
	host := request.URL.Hostname()
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s did not answer in time", host)
		}
		return nil, fmt.Errorf("co:op could not reach %s", host)
	}
	defer response.Body.Close()
	switch code := response.StatusCode; {
	case code == http.StatusOK:
	case strings.HasSuffix(host, "github.com") && (code == http.StatusNotFound || code == http.StatusUnprocessableEntity):
		return nil, errNotFound
	case strings.HasSuffix(host, "github.com") && (code == http.StatusForbidden || code == http.StatusTooManyRequests):
		return nil, errors.New("GitHub takes no more requests from this network for now; try again in an hour")
	default:
		return nil, fmt.Errorf("%s answered %d", host, code)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("the download from %s stopped", host)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("the download from %s is larger than %d MiB", host, max(limit>>20, 1))
	}
	return data, nil
}
