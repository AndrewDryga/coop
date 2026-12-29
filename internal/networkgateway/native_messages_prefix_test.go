package networkgateway

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// The Claude adapter's own lines for each credential family. The request lines under the prefix are
// the pinned client's: count_tokens is what its sessions on this host were refused, and the threads
// path is the template the 2.1.358 client holds.
func TestNativeBrokerAdmitsClaudeMessagesPrefix(t *testing.T) {
	under := []string{
		"/v1/messages/count_tokens?beta=true",
		"/v1/messages/threads/thread_01AbCdEf/messages?beta=true",
		"/v1/messages/threads/thread_01AbCdEf/messages",
		"/v1/messages/batches?beta=true", // a prefix is a prefix: the provider decides what a subscription may post
	}
	type request struct{ method, target string }
	refused := []request{
		{"GET", "/v1/messages/batches"}, {"DELETE", "/v1/messages/batches/msgbatch_01"},
		{"PUT", "/v1/messages/count_tokens?beta=true"}, {"PATCH", "/v1/messages/count_tokens?beta=true"},
		{"POST", "/v1/messages"}, {"POST", "/v1/messages/"}, {"POST", "/v1/messages/count_tokens/"},
		{"POST", "/v1/messagesx?beta=true"}, {"POST", "/v1/messages_other/x?beta=true"},
		{"POST", "/v1/models?beta=true"}, {"POST", "/v1/files?beta=true"}, {"POST", "/api/oauth/profile"},
		{"POST", "/v1/messages/../files?beta=true"}, {"POST", "/v1/messages/./count_tokens?beta=true"},
		{"POST", "/v1/messages/threads//messages?beta=true"},
		{"POST", "/v1/messages/%2e%2e/files?beta=true"}, {"POST", "/v1/messages/a%2Fb?beta=true"}, {"POST", "/v1/messages/%63ount_tokens?beta=true"},
		{"POST", "/v1/messages/count_tokens?"}, {"POST", "/v1/messages/count_tokens?beta=false"},
		{"POST", "/v1/messages/count_tokens?beta=true&next=x"}, {"POST", "/v1/messages/count_tokens?beta=true&beta=true"},
	}
	for _, family := range []struct {
		selection, header, prefix string
		admitsUnder               bool
	}{{"claude-oauth", "Authorization", "Bearer ", true}, {"apikey", "X-Api-Key", "", false}} {
		t.Run(family.selection, func(t *testing.T) {
			f := newNativeTransportFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.URL.RequestURI()) }),
				nativeAdapterRoutes(t, "claude", family.selection, "api.anthropic.com", ""))
			send := func(method, target string) (int, string, bool) {
				before := f.forwarded.Load()
				request := f.request(t, target)
				request.Header.Del("Authorization")
				request.Header.Set(family.header, family.prefix+"public-selector")
				request.Method, request.Body = method, io.NopCloser(strings.NewReader("{}"))
				response, body := nativeResponse(t, f.client, request)
				return response.StatusCode, body, f.forwarded.Load() != before
			}
			if status, body, forwarded := send("POST", "/v1/messages?beta=true"); status != http.StatusOK || !forwarded || body != "/v1/messages?beta=true" {
				t.Fatalf("the exact Messages request was refused or changed: status=%d upstream saw %q", status, body)
			}
			for _, target := range under {
				status, body, forwarded := send("POST", target)
				if family.admitsUnder && (status != http.StatusOK || !forwarded || body != target) {
					t.Fatalf("POST %s refused or changed: status=%d upstream saw %q", target, status, body)
				}
				if !family.admitsUnder && (status != http.StatusForbidden || forwarded) {
					t.Fatalf("POST %s admitted for %s: status=%d", target, family.selection, status)
				}
			}
			for _, test := range refused {
				if status, _, forwarded := send(test.method, test.target); status != http.StatusForbidden || forwarded {
					t.Fatalf("%s %s admitted: status=%d forwarded=%v", test.method, test.target, status, forwarded)
				}
			}
		})
	}
}
