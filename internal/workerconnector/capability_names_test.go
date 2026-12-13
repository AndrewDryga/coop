package workerconnector

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestWorkerFreshnessCapabilityRequiresLiveSessionDaemonProof(t *testing.T) {
	api := &capabilityAPI{response: json.RawMessage(`{"repository_freshness_receipt_versions":[2]}`)}
	got := LiveCapabilities(context.Background(), api)
	if len(got) != 1 || got[0].Name != repositoryFreshnessCapabilityName ||
		got[0].Version != repositoryFreshnessCapabilityVersion {
		t.Fatalf("live capabilities = %+v", got)
	}
	if api.request.Method != "GET" || api.request.Path != "/v1/capabilities" || len(api.request.Body) != 0 {
		t.Fatalf("capability request = %+v", api.request)
	}

	for name, scripted := range map[string]*capabilityAPI{
		"no endpoint": {err: errors.New("404")},
		"malformed":   {response: json.RawMessage(`{"repository_freshness_receipt_versions":[1]}`)},
	} {
		t.Run(name, func(t *testing.T) {
			got := LiveCapabilities(context.Background(), scripted)
			if len(got) != 0 {
				t.Fatalf("unproven capabilities = %+v", got)
			}
		})
	}
}

type capabilityAPI struct {
	request  Request
	response json.RawMessage
	err      error
}

func TestControllerToolsCapabilityRequiresExactLiveProof(t *testing.T) {
	for _, test := range []struct {
		body string
		want int
	}{
		{`{"controller_tools_versions":[1]}`, 1},
		{`{}`, 0},
		{`{"controller_tools_versions":[2]}`, 0},
		{`{"controller_tools_versions":[1,2]}`, 0},
	} {
		got := LiveCapabilities(context.Background(), &capabilityAPI{response: json.RawMessage(test.body)})
		if len(got) != test.want || (test.want == 1 && (got[0].Name != "controller-tools" || got[0].Version != "1")) {
			t.Fatalf("capability for %s = %+v", test.body, got)
		}
	}
}

func TestProjectSecretsCapabilityRequiresExactLiveProof(t *testing.T) {
	for _, test := range []struct {
		body string
		want int
	}{
		{`{"project_secrets_versions":[1]}`, 1},
		{`{}`, 0},
		{`{"project_secrets_versions":[2]}`, 0},
	} {
		got := LiveCapabilities(context.Background(), &capabilityAPI{response: json.RawMessage(test.body)})
		if len(got) != test.want || (test.want == 1 && (got[0].Name != "project-secrets" || got[0].Version != "1")) {
			t.Fatalf("capability for %s = %+v", test.body, got)
		}
	}
}

func TestJobSetupCapabilityRequiresExactLiveDaemonProof(t *testing.T) {
	for _, test := range []struct {
		body string
		want bool
	}{
		{`{"job_spec_versions":[2]}`, true},
		{`{}`, false},
		{`{"job_spec_versions":[1]}`, false},
		{`{"job_spec_versions":[1,2]}`, false},
		{`{"job_spec_versions":[2],"unknown":true}`, false},
	} {
		found := false
		for _, capability := range LiveCapabilities(context.Background(), &capabilityAPI{response: json.RawMessage(test.body)}) {
			found = found || capability.Name == "job-setup" && capability.Version == "2"
		}
		if found != test.want {
			t.Fatalf("job setup capability for %s = %t, want %t", test.body, found, test.want)
		}
	}
}

func (a *capabilityAPI) Do(_ context.Context, request Request) (json.RawMessage, error) {
	a.request = request
	return a.response, a.err
}

// A controller names a reviewed commit only for a daemon that proves it accepts the field.
func TestReviewCommitMessageCapabilityRequiresExactLiveProof(t *testing.T) {
	for _, test := range []struct {
		body string
		want int
	}{
		{`{"review_commit_message_versions":[1]}`, 1},
		{`{}`, 0},
		{`{"review_commit_message_versions":[2]}`, 0},
	} {
		got := LiveCapabilities(context.Background(), &capabilityAPI{response: json.RawMessage(test.body)})
		if len(got) != test.want || (test.want == 1 && (got[0].Name != "review-commit-message" || got[0].Version != "1")) {
			t.Fatalf("capability for %s = %+v", test.body, got)
		}
	}
}

func TestExistingPRPublicationCapabilityRequiresExactLiveProof(t *testing.T) {
	for _, test := range []struct {
		body string
		want int
	}{
		{`{"existing_pr_publication_versions":[1]}`, 1},
		{`{}`, 0},
		{`{"existing_pr_publication_versions":[2]}`, 0},
		{`{"existing_pr_publication_versions":[1,2]}`, 0},
	} {
		got := LiveCapabilities(context.Background(), &capabilityAPI{response: json.RawMessage(test.body)})
		if len(got) != test.want || (test.want == 1 && (got[0].Name != "existing-pr-publication" || got[0].Version != "1")) {
			t.Fatalf("capability for %s = %+v", test.body, got)
		}
	}
}

func TestExistingPRCheckOverrideCapabilityRequiresExactLiveProof(t *testing.T) {
	for _, test := range []struct {
		body string
		want int
	}{
		{`{"existing_pr_check_override_versions":[1]}`, 1},
		{`{}`, 0},
		{`{"existing_pr_check_override_versions":[2]}`, 0},
		{`{"existing_pr_check_override_versions":[1,2]}`, 0},
	} {
		got := LiveCapabilities(context.Background(), &capabilityAPI{response: json.RawMessage(test.body)})
		if len(got) != test.want || (test.want == 1 && (got[0].Name != "existing-pr-check-override" || got[0].Version != "1")) {
			t.Fatalf("capability for %s = %+v", test.body, got)
		}
	}
}

// A new connector must not promise project runtimes while its older daemon still ignores them.
func TestProjectRuntimeCapabilityRequiresExactLiveDaemonProof(t *testing.T) {
	for _, test := range []struct {
		body string
		want bool
	}{
		{`{"project_runtime_versions":[1]}`, true},
		{`{}`, false},
		{`{"project_runtime_versions":[2]}`, false},
		{`{"project_runtime_versions":[1,2]}`, false},
		{`{"project_runtime_versions":[1],"unknown":true}`, false},
	} {
		found := false
		for _, capability := range LiveCapabilities(context.Background(), &capabilityAPI{response: json.RawMessage(test.body)}) {
			found = found || capability.Name == "project-runtime" && capability.Version == "1"
		}
		if found != test.want {
			t.Fatalf("project runtime capability for %s = %t, want %t", test.body, found, test.want)
		}
	}
}

func TestJobPresetCapabilityRequiresExactLiveDaemonProof(t *testing.T) {
	for _, test := range []struct {
		body string
		want bool
	}{
		{`{"job_preset_versions":[1]}`, true},
		{`{}`, false},
		{`{"job_preset_versions":[2]}`, false},
		{`{"job_preset_versions":[1,2]}`, false},
		{`{"job_preset_versions":[1],"unknown":true}`, false},
	} {
		found := false
		for _, capability := range LiveCapabilities(context.Background(), &capabilityAPI{response: json.RawMessage(test.body)}) {
			found = found || capability.Name == "job-preset" && capability.Version == "1"
		}
		if found != test.want {
			t.Fatalf("job preset capability for %s = %t, want %t", test.body, found, test.want)
		}
	}
}

// A controller asks for a provider's fast mode (a +fast target) only on a worker whose job parser
// accepts it; an older worker refuses the whole job as an invalid target.
func TestFastTargetCapabilityRequiresExactLiveProof(t *testing.T) {
	for _, test := range []struct {
		body string
		want int
	}{
		{`{"fast_target_versions":[1]}`, 1},
		{`{}`, 0},
		{`{"fast_target_versions":[2]}`, 0},
		{`{"fast_target_versions":[1,2]}`, 0},
	} {
		got := LiveCapabilities(context.Background(), &capabilityAPI{response: json.RawMessage(test.body)})
		if len(got) != test.want || (test.want == 1 && (got[0].Name != "fast-target" || got[0].Version != "1")) {
			t.Fatalf("capability for %s = %+v", test.body, got)
		}
	}
}

// A controller sends a checkpoint naming an upstream revision only to a worker that can restore it.
func TestCheckpointUpstreamCapabilityRequiresExactLiveProof(t *testing.T) {
	for _, test := range []struct {
		body string
		want int
	}{
		{`{"checkpoint_upstream_versions":[1]}`, 1},
		{`{}`, 0},
		{`{"checkpoint_upstream_versions":[2]}`, 0},
		{`{"checkpoint_upstream_versions":[1,2]}`, 0},
	} {
		got := LiveCapabilities(context.Background(), &capabilityAPI{response: json.RawMessage(test.body)})
		if len(got) != test.want || (test.want == 1 && (got[0].Name != "checkpoint-upstream" || got[0].Version != "1")) {
			t.Fatalf("capability for %s = %+v", test.body, got)
		}
	}
}

func TestServiceMemoryRequiresSeparateProof(t *testing.T) {
	for _, pair := range []struct {
		body  string
		count int
	}{
		{`{"project_service_budget_versions":[1]}`, 1},
		{`{"project_service_budget_versions":[1],"project_service_memory_versions":[1]}`, 2},
		{`{"project_service_budget_versions":[1],"project_service_memory_versions":[2]}`, 1},
	} {
		got := LiveCapabilities(context.Background(), &capabilityAPI{response: json.RawMessage(pair.body)})
		if len(got) != pair.count || (pair.count == 2 && (got[1].Name != "project-service-memory" || got[1].Version != "1")) {
			t.Fatalf("%s returned %+v", pair.body, got)
		}
	}
}
