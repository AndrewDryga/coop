package egress

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

// RequestLine is one request a project secret may be used for, written the way a person reads a
// request: "GET https://api.github.com/repos/o/r/**". GET also covers HEAD and ANY covers every
// method. In the path, "*" is one segment and "**" is any number of them, including none. A line
// matches every query string, so it names none.
type RequestLine struct {
	Method string `json:"method"`
	Host   string `json:"host"` // a NormalizeDomain name; "*.example.com" is one label under it
	Path   string `json:"path"` // "/" or segments with no trailing slash
}

const (
	maxRequestLineBytes    = 512
	maxRequestLineSegments = 32
)

var requestLineMethods = []string{"ANY", "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}

// ParseRequestLine reads one line of box.secrets. Its errors finish a sentence that names the line.
func ParseRequestLine(text string) (RequestLine, error) {
	if len(text) > maxRequestLineBytes {
		return RequestLine{}, fmt.Errorf("is longer than %d characters", maxRequestLineBytes)
	}
	fields := strings.Fields(text)
	if len(fields) != 2 {
		return RequestLine{}, errors.New(`needs a method and an https URL, such as "GET https://api.github.com/user"`)
	}
	method, url := fields[0], fields[1]
	if !slices.Contains(requestLineMethods, method) {
		return RequestLine{}, fmt.Errorf("starts with %q; use GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS or ANY", method)
	}
	rest, ok := strings.CutPrefix(url, "https://")
	if !ok {
		return RequestLine{}, errors.New("needs a URL that starts with https://")
	}
	host, path, ok := strings.Cut(rest, "/")
	if !ok {
		return RequestLine{}, errors.New("needs a path after the host, such as /** for every path")
	}
	path = "/" + path
	if strings.ContainsAny(host, ":@[]") {
		return RequestLine{}, errors.New("names a port or a user; a line is for port 443 and names only the host")
	}
	name, err := NormalizeDomain(host, true)
	if err != nil {
		return RequestLine{}, fmt.Errorf("has an invalid host: %w", err)
	}
	if strings.ContainsAny(path, "?#") {
		return RequestLine{}, errors.New("has a query or fragment; a line matches every query, so leave it out")
	}
	if path != "/" {
		if strings.HasSuffix(path, "/") {
			return RequestLine{}, errors.New("ends with /; leave the slash out, since a line matches a path with or without it")
		}
		segments := strings.Split(path[1:], "/")
		if len(segments) > maxRequestLineSegments {
			return RequestLine{}, fmt.Errorf("has more than %d path segments", maxRequestLineSegments)
		}
		for _, segment := range segments {
			switch {
			case segment == "":
				return RequestLine{}, errors.New("has an empty path segment")
			case segment == "." || segment == "..":
				return RequestLine{}, errors.New("has a . or .. path segment")
			case strings.Contains(segment, "*") && segment != "*" && segment != "**":
				return RequestLine{}, errors.New("has a * inside a path segment; * and ** stand for whole segments")
			case strings.ContainsFunc(segment, func(r rune) bool { return r <= ' ' || r == '%' || r == '\\' || r >= 0x7f }):
				return RequestLine{}, errors.New("has a space, %, \\ or non-ASCII character in its path")
			}
		}
	}
	return RequestLine{Method: method, Host: name, Path: path}, nil
}

// String is the line's canonical text, which ParseRequestLine reads back unchanged.
func (l RequestLine) String() string { return l.Method + " https://" + l.Host + l.Path }

// Matches reports whether a request this line covers: its method, the exact host the client named
// and its escaped path, which CleanRequestPath must already have accepted. A trailing slash on the
// request does not change what it names.
func (l RequestLine) Matches(method, host, escapedPath string) bool {
	switch l.Method {
	case "ANY":
	case "GET":
		if method != "GET" && method != "HEAD" {
			return false
		}
	default:
		if method != l.Method {
			return false
		}
	}
	if !MatchesDomain(l.Host, host) {
		return false
	}
	return matchSegments(pathSegments(l.Path), pathSegments(strings.TrimSuffix(escapedPath, "/")))
}

func pathSegments(path string) []string {
	path = strings.TrimPrefix(path, "/")
	if path == "" {
		return nil
	}
	return strings.Split(path, "/")
}

// matchSegments walks the pattern once over every split of the path, so "**" never backtracks.
func matchSegments(pattern, path []string) bool {
	reach := make([]bool, len(path)+1) // reach[j]: the pattern so far matches path[:j]
	reach[0] = true
	for _, segment := range pattern {
		next := make([]bool, len(path)+1)
		if segment == "**" {
			seen := false
			for j := range next {
				seen = seen || reach[j]
				next[j] = seen
			}
		} else {
			for j := 1; j < len(next); j++ {
				next[j] = reach[j-1] && (segment == "*" || segment == path[j-1])
			}
		}
		reach = next
	}
	return reach[len(path)]
}

// CleanRequestPath reports whether an escaped request path names one resource in plain segments, so
// a line can match it. Each segment must decode to valid UTF-8 with no slash, backslash, semicolon or
// control character, and must not be empty or start with "..": servers that decode or normalize
// such a segment (".." , "..;", "%2e%2e", an overlong "%c0%ae") would serve a different path than
// the one matched.
func CleanRequestPath(escaped string) bool {
	if escaped == "" || escaped[0] != '/' || len(escaped) > 4096 || strings.ContainsAny(escaped, "\\\x00\r\n\t ") {
		return false
	}
	for _, segment := range pathSegments(strings.TrimSuffix(escaped, "/")) {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "" || decoded == "." || strings.HasPrefix(decoded, "..") || !utf8.ValidString(decoded) ||
			strings.ContainsFunc(decoded, func(r rune) bool { return r < ' ' || r == 0x7f || r == '/' || r == '\\' || r == ';' }) {
			return false
		}
	}
	return true
}
