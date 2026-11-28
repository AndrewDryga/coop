package egress

import (
	"strings"
	"testing"
)

func TestParseRequestLineCanonicalizes(t *testing.T) {
	for text, want := range map[string]string{
		"GET https://api.github.com/repos/o/r/**":  "GET https://api.github.com/repos/o/r/**",
		"  POST   https://API.GitHub.com/graphql ": "POST https://api.github.com/graphql",
		"ANY https://*.github.com/**":              "ANY https://*.github.com/**",
		"DELETE https://api.github.com/":           "DELETE https://api.github.com/",
		"GET https://api.github.com/repos/*/r":     "GET https://api.github.com/repos/*/r",
	} {
		line, err := ParseRequestLine(text)
		if err != nil {
			t.Fatalf("ParseRequestLine(%q): %v", text, err)
		}
		if got := line.String(); got != want {
			t.Fatalf("ParseRequestLine(%q) = %q, want %q", text, got, want)
		}
		again, err := ParseRequestLine(line.String())
		if err != nil || again != line {
			t.Fatalf("canonical text %q does not read back: %+v, %v", line.String(), again, err)
		}
	}
}

func TestParseRequestLineRefusesWhatItCannotEnforce(t *testing.T) {
	for text, want := range map[string]string{
		"GET":                                                          "needs a method and an https URL",
		"get https://api.github.com/user":                              `starts with "get"`,
		"CONNECT https://api.github.com/user":                          `starts with "CONNECT"`,
		"GET http://api.github.com/user":                               "starts with https://",
		"GET https://api.github.com":                                   "needs a path",
		"GET https://api.github.com:8443/user":                         "port",
		"GET https://me@api.github.com/user":                           "user",
		"GET https://api.github.com/user?per_page=":                    "query",
		"GET https://api.github.com/user/":                             "ends with /",
		"GET https://api.github.com//user":                             "empty path segment",
		"GET https://api.github.com/a/../user":                         ". or ..",
		"GET https://api.github.com/repos/o*":                          "inside a path segment",
		"GET https://api.github.com/a%2Fb":                             "%",
		"GET https://localhost/user":                                   "invalid host",
		"GET https://*.com/user":                                       "invalid host",
		"GET https://api.github.com/" + strings.Repeat("a/", 40) + "a": "path segments",
		"GET https://api.github.com/" + strings.Repeat("a", 600):       "longer than",
	} {
		_, err := ParseRequestLine(text)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseRequestLine(%q) = %v, want an error containing %q", text, err, want)
		}
	}
}

func TestRequestLineMatches(t *testing.T) {
	type request struct{ method, host, path string }
	cases := []struct {
		line string
		yes  []request
		no   []request
	}{
		{"GET https://api.github.com/repos/o/r/**",
			[]request{{"GET", "api.github.com", "/repos/o/r"}, {"HEAD", "api.github.com", "/repos/o/r/"}, {"GET", "api.github.com", "/repos/o/r/issues/12"}},
			[]request{{"POST", "api.github.com", "/repos/o/r"}, {"GET", "api.github.com", "/repos/o/other"}, {"GET", "uploads.github.com", "/repos/o/r"}, {"GET", "api.github.com", "/repos/o"}}},
		{"POST https://api.github.com/graphql",
			[]request{{"POST", "api.github.com", "/graphql"}, {"POST", "api.github.com", "/graphql/"}},
			[]request{{"GET", "api.github.com", "/graphql"}, {"POST", "api.github.com", "/graphql/x"}, {"POST", "api.github.com", "/"}}},
		{"ANY https://*.github.com/**",
			[]request{{"DELETE", "api.github.com", "/repos/o/r"}, {"PUT", "uploads.github.com", "/"}},
			[]request{{"GET", "github.com", "/"}, {"GET", "a.b.github.com", "/"}, {"GET", "github.com.evil.dev", "/"}}},
		{"GET https://api.github.com/repos/*/r/**/comments",
			[]request{{"GET", "api.github.com", "/repos/o/r/comments"}, {"GET", "api.github.com", "/repos/x/r/issues/1/comments"}},
			[]request{{"GET", "api.github.com", "/repos/r/comments"}, {"GET", "api.github.com", "/repos/o/r/issues/comments/1"}}},
		{"HEAD https://api.github.com/user",
			[]request{{"HEAD", "api.github.com", "/user"}},
			[]request{{"GET", "api.github.com", "/user"}}},
		{"GET https://api.github.com/",
			[]request{{"GET", "api.github.com", "/"}},
			[]request{{"GET", "api.github.com", "/user"}}},
	}
	for _, c := range cases {
		line, err := ParseRequestLine(c.line)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range c.yes {
			if !line.Matches(r.method, r.host, r.path) {
				t.Errorf("%s should match %s %s%s", c.line, r.method, r.host, r.path)
			}
		}
		for _, r := range c.no {
			if line.Matches(r.method, r.host, r.path) {
				t.Errorf("%s should not match %s %s%s", c.line, r.method, r.host, r.path)
			}
		}
	}
}

func TestMatchSegmentsManyDoubleStarsStaysLinear(t *testing.T) {
	pattern := strings.Split(strings.Repeat("**/", 16)+"x", "/")
	path := strings.Split(strings.Repeat("a/", 64)+"b", "/")
	if matchSegments(pattern, path) {
		t.Fatal("a path that never ends in x matched")
	}
}

func TestCleanRequestPath(t *testing.T) {
	for path, want := range map[string]bool{
		"/":                             true,
		"/repos/o/r":                    true,
		"/repos/o/r/":                   true,
		"/repos/o%20r/issues":           true,
		"":                              false,
		"repos":                         false,
		"//repos":                       false,
		"/repos//r":                     false,
		"/repos/./r":                    false,
		"/repos/o/r/../../user":         false,
		"/repos/o%2Fr":                  false,
		"/repos/o%2fr":                  false,
		"/repos/%2e%2e/user":            false,
		"/repos/o%5Cr":                  false,
		"/repos\\user":                  false,
		"/repos/o r":                    false,
		"/repos/%00":                    false,
		"/v1/acme/..;/admin":            false,
		"/v1/acme/..%3b/admin":          false,
		"/v1/acme/..%20/admin":          false,
		"/v1/%c0%ae%c0%ae/admin":        false,
		"/v1/a;b":                       false,
		"/v1/%ZZ":                       false,
		"/.well-known/openid":           true,
		"/repos/o/file%2etxt":           true,
		"/repos/o/%E2%9C%93.md":         true,
		"/" + strings.Repeat("a", 5000): false,
	} {
		if got := CleanRequestPath(path); got != want {
			t.Errorf("CleanRequestPath(%q) = %v, want %v", path, got, want)
		}
	}
}
