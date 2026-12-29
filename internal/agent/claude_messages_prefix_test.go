package agent

import (
	"reflect"
	"testing"
)

// Only a subscription sign-in sends model requests under /v1/messages/, so only its family admits
// the prefix: POST alone, with the client's own beta query or none.
func TestClaudeBrokerAdmitsTheMessagesPrefixOnlyForSubscriptions(t *testing.T) {
	under := func(selection string) (found []NativeBrokerRoute) {
		routes, err := claudeBrokerRoutes(selection)
		if err != nil {
			t.Fatal(err)
		}
		for _, route := range routes {
			if route.Path == "/v1/messages/" || route.Host == "api.anthropic.com" && route.Segment != "" {
				found = append(found, route)
			}
		}
		return found
	}
	want := []NativeBrokerRoute{{Host: "api.anthropic.com", Method: "POST", Path: "/v1/messages/", Segment: "segments",
		Queries: []NativeBrokerQuery{{Name: "beta", Values: []string{"true"}, Optional: true}},
		Header:  "Authorization", HeaderPrefix: "Bearer "}}
	if got := under("claude-oauth"); !reflect.DeepEqual(got, want) {
		t.Fatalf("subscription routes under the Messages prefix = %#v, want %#v", got, want)
	}
	if got := under("apikey"); len(got) != 0 {
		t.Fatalf("API-key family admits paths under the Messages prefix: %#v", got)
	}
}
