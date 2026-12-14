package box

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
)

// offerReview is a review a yes to the db offer would commit: before with the db rule added, over the
// definition the offer pinned. before nil is a first approval.
func offerReview(t *testing.T, before *networkstate.Approval) (*ProjectNetworkApproval, *ServicesNeedRules) {
	t.Helper()
	digest := strings.Repeat("a", 64)
	offer := &ServicesNeedRules{Services: []ServiceDraft{{Name: "db", Ports: []int{5432}}}, digests: map[string]string{"db": digest}}
	after := &networkstate.Approval{Version: 4, ProjectID: "project", ProjectAnchor: "anchor", Posture: egress.Filtered}
	if before != nil {
		after = copyApprovalForTest(t, before)
	}
	rules, err := egress.NormalizeRules(append(after.Envelope, egress.Rule{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}))
	if err != nil {
		t.Fatal(err)
	}
	after.Envelope, after.Services = rules, map[string]string{"db": digest}
	return &ProjectNetworkApproval{store: &networkstate.Store{}, review: networkstate.ApprovalReview{Before: before, After: after}}, offer
}

func copyApprovalForTest(t *testing.T, a *networkstate.Approval) *networkstate.Approval {
	t.Helper()
	data, err := json.Marshal(a)
	var copied networkstate.Approval
	if err == nil {
		err = json.Unmarshal(data, &copied)
	}
	if err != nil {
		t.Fatal(err)
	}
	return &copied
}

// named is what BeyondOffer names, in one line.
func named(review *ProjectNetworkApproval, offer *ServicesNeedRules) string {
	return strings.Join(review.BeyondOffer(offer), ", ")
}

// A yes to the service-rules offer saves exactly the approval it starts from plus the offered rules.
// Every field a Commit saves is compared, so a change to any of them, box.secrets and box.ssh
// included, is named; a field this table does not know fails until BeyondOffer compares it.
func TestBeyondOfferNamesEveryFieldTheOfferDidNotShow(t *testing.T) {
	names := map[string]string{
		"version":          networkstate.ProjectApprovalMarker,
		"project_id":       networkstate.ProjectApprovalMarker,
		"project_anchor":   networkstate.ProjectApprovalMarker,
		"posture":          "box.egress",
		"envelope":         "box.egress_rules",
		"features":         "box.egress_rules",
		"services":         `Compose service "x"`,
		"secrets":          "box.secrets",
		"optional_secrets": "box.secrets",
		"ssh":              "box.ssh",
	}
	docs, err := egress.NormalizeRules([]egress.Rule{{To: egress.Destination{Domain: "docs.example.com"}, Protocol: "tls", Ports: []int{443}}})
	if err != nil {
		t.Fatal(err)
	}
	before := &networkstate.Approval{Version: 4, ProjectID: "project", ProjectAnchor: "anchor", Posture: egress.Filtered, Envelope: docs,
		Secrets: map[string][]string{"GH_TOKEN": {"GET https://api.github.com/user"}},
		SSH:     []networkstate.SSHGrant{{Host: "git.example.com", Port: 22, User: "deploy", UseKey: "SHA256:key", HostKeys: []string{"ssh-ed25519 AAAA"}}}}
	if review, offer := offerReview(t, before); review.BeyondOffer(offer) != nil {
		t.Fatalf("the offer alone named %q", named(review, offer))
	}
	fields := reflect.TypeFor[networkstate.Approval]()
	for i := range fields.NumField() {
		tag := strings.Split(fields.Field(i).Tag.Get("json"), ",")[0]
		want, ok := names[tag]
		if !ok {
			t.Errorf("networkstate.Approval.%s is saved by a yes, but BeyondOffer does not compare it", fields.Field(i).Name)
			continue
		}
		review, offer := offerReview(t, before)
		field := reflect.ValueOf(review.review.After).Elem().Field(i)
		switch field.Kind() {
		case reflect.String:
			field.SetString(field.String() + "x")
		case reflect.Int:
			field.SetInt(field.Int() + 1)
		case reflect.Slice:
			field.Set(reflect.Append(field, reflect.Zero(field.Type().Elem())))
		case reflect.Map:
			changed := reflect.MakeMap(field.Type())
			for _, key := range field.MapKeys() {
				changed.SetMapIndex(key, field.MapIndex(key))
			}
			changed.SetMapIndex(reflect.ValueOf("x"), reflect.Zero(field.Type().Elem()))
			field.Set(changed)
		default:
			t.Fatalf("networkstate.Approval.%s is a %s, which this test cannot change", fields.Field(i).Name, field.Kind())
		}
		if got := named(review, offer); got != want {
			t.Errorf("a changed %s named %q, want %q", tag, got, want)
		}
	}

	// Several changes are each named, the project file's keys first.
	review, offer := offerReview(t, before)
	review.review.After.Secrets = nil
	review.review.After.SSH = nil
	review.review.After.Services["db"] = strings.Repeat("b", 64)
	review.review.After.Services["cache\n✓ Approved"] = strings.Repeat("c", 64) // a dependency's name is the file's
	if got, want := named(review, offer), `box.secrets, box.ssh, Compose service "cache\n✓ Approved", Compose service "db"`; got != want {
		t.Errorf("named %q, want %q", got, want)
	}
	// A rule the approval had and the file dropped is a change too, though it narrows.
	review, offer = offerReview(t, before)
	review.review.After.Envelope = slices.DeleteFunc(review.review.After.Envelope, func(rule egress.Rule) bool { return rule.To.Domain != "" })
	if got := named(review, offer); got != "box.egress_rules" {
		t.Errorf("a dropped rule named %q", got)
	}
	// An offered service whose definition the review does not pin is named too.
	review, offer = offerReview(t, before)
	delete(review.review.After.Services, "db")
	if got := named(review, offer); got != `Compose service "db"` {
		t.Errorf("a service left unpinned named %q", got)
	}
}

// A first approval starts from nothing: the offered rules in filtered mode save, and secrets or SSH the
// question never showed do not.
func TestBeyondOfferOnAFirstApproval(t *testing.T) {
	review, offer := offerReview(t, nil)
	if got := review.BeyondOffer(offer); got != nil {
		t.Fatalf("the offer alone named %q", got)
	}
	review.review.After.Secrets = map[string][]string{"GH_TOKEN": {"GET https://api.github.com/user"}}
	review.review.After.SSH = []networkstate.SSHGrant{{Host: "git.example.com", Port: 22}}
	if got := named(review, offer); got != "box.secrets, box.ssh" {
		t.Errorf("named %q", got)
	}
	review, offer = offerReview(t, nil)
	review.review.After.Posture = egress.Open
	if got := named(review, offer); got != "box.egress" {
		t.Errorf("open named %q", got)
	}
	// Nothing to commit is no answer to the offer either.
	if got := named(&ProjectNetworkApproval{unchanged: true}, offer); got != "This project's files" {
		t.Errorf("an unchanged review named %q", got)
	}
}
