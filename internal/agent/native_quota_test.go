package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/nativeauth"
)

type nativeQuotaTransport func(*http.Request) (*http.Response, error)

func (f nativeQuotaTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNativeQuotaUsesCanonicalAuthority(t *testing.T) {
	for _, name := range Names() {
		t.Run(name, func(t *testing.T) {
			ag, _ := Get(name)
			files := nativeauth.Files(t, name, "work")
			if name == "claude" {
				files[".credentials.json"] = []byte(strings.Replace(string(files[".credentials.json"]), "account:read", "user:profile", 1))
			}
			state, err := ag.NativeCredentials().Inspect(files, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			requests := 0
			original := http.DefaultTransport
			http.DefaultTransport = nativeQuotaTransport(func(r *http.Request) (*http.Response, error) {
				requests++
				if r.Header.Get("Authorization") != "Bearer "+state.AccessToken {
					t.Fatal("quota did not use the selected canonical grant")
				}
				body := `{}`
				switch name {
				case "claude":
					endpoint := "https://api.anthropic.com/api/oauth/usage"
					if requests == 2 {
						endpoint += "?cedar_ember=1&skip_spend=1"
					}
					if requests > 2 || r.URL.String() != endpoint || r.Method != http.MethodGet {
						t.Fatal("wrong Claude quota route")
					}
				case "codex":
					if r.URL.String() != "https://chatgpt.com/backend-api/wham/usage" || r.Header.Get("Chatgpt-Account-Id") != state.AccountID {
						t.Fatal("wrong Codex quota authority")
					}
					body = `{"rate_limit_reset_credits":{"available_count":0}}`
				case "antigravity":
					// agy's own two calls, from its captured request bodies.
					data, _ := io.ReadAll(r.Body)
					if r.Header.Get("User-Agent") != "coop (antigravity/cli/"+antigravityVersion+")" {
						t.Fatalf("Antigravity quota User-Agent = %q", r.Header.Get("User-Agent"))
					}
					switch {
					case requests == 1 && r.Method == http.MethodPost && r.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist" && string(data) == `{"metadata":{"ideType":"ANTIGRAVITY"}}`:
						body = `{"cloudaicompanionProject":"fixture-project","currentTier":{"name":"Free"}}`
					case requests == 2 && r.Method == http.MethodPost && r.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary" && string(data) == `{"project":"fixture-project"}`:
						body = `{"buckets":[{"bucketId":"weekly","displayName":"Weekly limit","window":"WEEKLY","remainingFraction":0.75,"remainingAmount":"300","resetTime":"2026-12-08T00:00:00Z"}]}`
					default:
						t.Fatalf("wrong Antigravity quota request %d: %s %s %s", requests, r.Method, r.URL, data)
					}
				case "grok":
					if r.URL.String() != "https://cli-chat-proxy.grok.com/v1/billing?format=credits" || r.Header.Get("X-Userid") != state.AccountID {
						t.Fatal("wrong Grok quota authority")
					}
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			t.Cleanup(func() { http.DefaultTransport = original })
			currentCalls := 0
			input := UsageQuotaInput{Current: func(ctx context.Context, deadline time.Time) (NativeCredentialState, map[string][]byte, error) {
				currentCalls++
				if ctx.Err() != nil || !deadline.After(time.Now()) {
					t.Fatal("quota renewal lost its deadline")
				}
				return state, files, nil
			}}
			// Filesystem setup must not consume the quota request's deadline.
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if name == "antigravity" {
				quota, err := ag.Usage().Quota(ctx, input)
				if err != nil || currentCalls != 1 || requests != 2 || quota.Plan != "Free" || len(quota.Buckets) != 1 ||
					quota.Buckets[0].Name != "WEEKLY" || quota.Buckets[0].Used == nil || *quota.Buckets[0].Used != 25 || quota.Buckets[0].Remaining != "300" {
					t.Fatalf("Antigravity quota = %+v, %v; authority calls %d, requests %d", quota, err, currentCalls, requests)
				}
				// An API key has no quota to read, and no sign-in reads as a missing one.
				if quota, err := ag.Usage().Quota(ctx, UsageQuotaInput{APIKey: true}); err != nil || quota.Auth != "API key" || requests != 2 {
					t.Fatalf("API-key quota = %+v, %v", quota, err)
				}
				if _, err := ag.Usage().Quota(ctx, UsageQuotaInput{}); !errors.Is(err, ErrUsageSignIn) {
					t.Fatalf("quota with no sign-in = %v, want ErrUsageSignIn", err)
				}
			} else if _, err := ag.Usage().Quota(ctx, input); err != nil || currentCalls != 1 || requests == 0 {
				t.Fatalf("canonical quota = %v; authority calls %d, requests %d", err, currentCalls, requests)
			}
			before := requests
			input.Current = func(context.Context, time.Time) (NativeCredentialState, map[string][]byte, error) {
				return NativeCredentialState{}, nil, errors.New("revoked")
			}
			if _, err := ag.Usage().Quota(ctx, input); err == nil || requests != before {
				t.Fatal("failed canonical authority fell back or reached quota endpoint")
			} else if errors.Is(err, ErrUsageSignIn) {
				t.Fatal("a failed renewal must not read as a broken sign-in")
			}
		})
	}
}
