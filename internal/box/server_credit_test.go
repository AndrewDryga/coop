package box

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
)

func TestOpenRouterCreditReadsTheBalanceAndTheKeyLimit(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		switch r.URL.Path {
		case "/v1/credits":
			_, _ = w.Write([]byte(`{"data":{"total_credits":25,"total_usage":5.5}}`))
		case "/v1/key":
			_, _ = w.Write([]byte(`{"data":{"limit":10,"limit_remaining":2.5,"limit_reset":"monthly","usage":7.5}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	quota, err := openRouterCredit(context.Background(), server.URL+"/v1", "sk-test")
	if err != nil || len(quota.Buckets) != 2 {
		t.Fatalf("quota = %+v, %v", quota, err)
	}
	credit, own := quota.Buckets[0], quota.Buckets[1]
	if credit.Name != "Credit" || credit.Remaining != "$19.50 left of $25.00" || credit.Used == nil || *credit.Used != 22 {
		t.Errorf("credit = %+v", credit)
	}
	if own.Name != "Key limit, monthly" || own.Remaining != "$2.50 left of $10.00" || own.Used == nil || *own.Used != 75 {
		t.Errorf("key limit = %+v", own)
	}
}

// A key its owner did not make is refused the account's credit, and a key with no limit reports
// none: the account then has nothing to show, which is not an error.
func TestOpenRouterCreditWithARefusedBalanceAndNoKeyLimit(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"limit":null,"limit_remaining":null,"usage":1}}`))
	}))
	defer server.Close()
	quota, err := openRouterCredit(context.Background(), server.URL+"/v1", "sk-test")
	if err != nil || len(quota.Buckets) != 0 {
		t.Fatalf("quota = %+v, %v", quota, err)
	}
}

// The key goes only to the endpoint: a redirect is not followed, and an error never repeats an
// answer's body or the key.
func TestOpenRouterCreditFollowsNoRedirectAndNamesOnlyTheStatus(t *testing.T) {
	t.Parallel()
	var elsewhere int
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere++ }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" {
			http.Redirect(w, r, other.URL, http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"bad key sk-test"}`))
	}))
	defer server.Close()
	_, err := openRouterCredit(context.Background(), server.URL+"/v1", "sk-test")
	if err == nil || !errors.Is(err, agents.ErrUsageSignIn) || strings.Contains(err.Error(), "sk-test") || strings.Contains(err.Error(), "bad key") {
		t.Fatalf("err = %v", err)
	}
	if elsewhere != 0 {
		t.Fatalf("the key followed a redirect %d times", elsewhere)
	}
}

// A reset word OpenRouter does not document is not shown, and a figure no balance can have gives
// no row: both come from the server.
func TestOpenRouterCreditShowsOnlyKnownWordsAndPlausibleAmounts(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" {
			_, _ = w.Write([]byte(`{"data":{"total_credits":1e300,"total_usage":-1e300}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"limit":10,"limit_remaining":4,"limit_reset":"hourly\u001b[31m"}}`))
	}))
	defer server.Close()
	quota, err := openRouterCredit(context.Background(), server.URL+"/v1", "sk-test")
	if err != nil || len(quota.Buckets) != 1 || quota.Buckets[0].Name != "Key limit" || quota.Buckets[0].Remaining != "$4.00 left of $10.00" {
		t.Fatalf("quota = %+v, %v", quota, err)
	}
}
