package networkstate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
)

func admissionMode(mode egress.Mode) *egress.Mode { return &mode }

// previewLaunchMode is the launch's reading of a preview (box.AdmitNetwork): a pending request
// is the refusal, returned as the *PendingApproval itself.
func previewLaunchMode(path, project string, exposed []string, input Admission) (egress.Mode, error) {
	preview, err := PreviewAdmission(path, project, exposed, input)
	if err != nil {
		return "", err
	}
	if preview.Pending != nil {
		return "", preview.Pending
	}
	return preview.Mode, nil
}

func TestAdmissionPreviewChecksEnvelopeWithoutReadingFeatureBundles(t *testing.T) {
	root, project := filepath.Join(t.TempDir(), "network"), t.TempDir()
	request := egress.Rule{To: egress.Destination{Provider: "model", Features: []string{"cloud-mcp"}}}
	input := Admission{Requests: []egress.Rule{request}}
	if _, err := previewLaunchMode(root, project, nil, input); err == nil || !strings.Contains(err.Error(), "are not approved yet") {
		t.Fatal("unapproved preview proceeded", err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("denial created authority", err)
	}
	s, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	bundle := egress.Bundle{Provider: "model", Client: egress.ClientCLI, Backend: "direct", AuthMode: "key", Version: "1", Features: map[string][]egress.Rule{"cloud-mcp": {rule("mcp.example.com")}}}
	if err := approve(s, project, egress.Filtered, input.Requests, []egress.Bundle{bundle}); err != nil {
		t.Fatal(err)
	}
	if mode, err := previewLaunchMode(root, project, nil, input); err != nil || mode != egress.Filtered {
		t.Fatal("approved feature needs no bundle for preliminary envelope check", mode, err)
	}
	input.Requests = []egress.Rule{rule("outside.example.com")}
	if _, err := previewLaunchMode(root, project, nil, input); err == nil || !strings.Contains(err.Error(), "changed since your last approval") {
		t.Fatal("changed envelope proceeded", err)
	}
}

func TestAdmissionPreviewDoesNotCreateOrRepairAuthority(t *testing.T) {
	root, project := filepath.Join(t.TempDir(), "network"), t.TempDir()
	input := Admission{ProjectMode: admissionMode(egress.Filtered)}
	mode, err := previewLaunchMode(root, project, nil, input)
	if err != nil || mode != egress.Filtered {
		t.Fatal(mode, err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview created authority", err)
	}
	store, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := approve(store, project, egress.None, nil, nil); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// A project that names no mode keeps the remembered one; one that names a
	// different mode than the human approved is a pending review, not a posture.
	mode, err = previewLaunchMode(root, project, nil, Admission{})
	if err != nil || mode != egress.None {
		t.Fatal("preview ignored remembered posture", mode, err)
	}
	var pending *PendingApproval
	if _, err := previewLaunchMode(root, project, nil, input); !errors.As(err, &pending) || !strings.Contains(pending.Reason, "since your last approval") {
		t.Fatal("a file asking for a mode the human did not approve was not pending", err)
	}
	if err := os.Remove(filepath.Join(root, "owner.key")); err != nil {
		t.Fatal(err)
	}
	if _, err := previewLaunchMode(root, project, nil, Admission{}); err == nil {
		t.Fatal("preview reset lost key over existing approval")
	}
	if _, err := os.Stat(filepath.Join(root, "owner.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview repaired owner key", err)
	}
}

func TestMovedCheckoutWithEmptyPolicyKeepsNetworkReviewBarrier(t *testing.T) {
	root := filepath.Join(t.TempDir(), "network")
	base := t.TempDir()
	oldPath, newPath := filepath.Join(base, "old"), filepath.Join(base, "new")
	if err := os.Mkdir(oldPath, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := approve(store, oldPath, egress.None, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	var pending *PendingApproval
	if _, err := previewLaunchMode(root, newPath, nil, Admission{}); !errors.As(err, &pending) ||
		!strings.Contains(pending.Reason, "no approval for its current location") {
		t.Fatalf("moved empty-policy preview = %v, want review barrier", err)
	}
	if _, err := store.Admit(newPath, Admission{}); !errors.As(err, &pending) {
		t.Fatalf("moved empty-policy launch = %v, want denial", err)
	}
	review, err := store.ReviewApproval(newPath, egress.None, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Approve(t.Context(), newPath, egress.None, nil, nil, nil, nil, nil, review.Digest); err != nil {
		t.Fatal(err)
	}
	if mode, err := previewLaunchMode(root, newPath, nil, Admission{}); err != nil || mode != egress.None {
		t.Fatalf("reviewed moved checkout = %s, %v", mode, err)
	}
}

func TestAdmissionDirectPresenceMatrix(t *testing.T) {
	choices := []*egress.Mode{nil, admissionMode(egress.Open), admissionMode(egress.Filtered), admissionMode(egress.None)}
	for _, invocation := range choices {
		for _, remembered := range choices {
			for _, preference := range choices {
				for _, project := range choices {
					var approval *Approval
					if remembered != nil {
						approval = &Approval{Posture: *remembered}
					}
					want := egress.Filtered // the built-in default when nothing chose
					for _, value := range []*egress.Mode{project, preference, remembered, invocation} {
						if value != nil {
							want = *value
						}
					}
					if invocation == nil && preference != nil && *preference == egress.None {
						want = egress.None // COOP_EGRESS=offline outranks a saved approval
					}
					input := Admission{InvocationMode: invocation, HostPreference: preference, ProjectMode: project}
					got, err := input.resolveMode(approval)
					if err != nil || got != want {
						t.Fatalf("presence: %#v approval=%#v: got %q %v, want %q", input, approval, got, err, want)
					}
				}
			}
		}
	}
}

// When nothing chose a mode — no flag, remembered approval, COOP_EGRESS, project mode or rule —
// the built-in default decides, and it is filtered. The preview says it was the default so a
// launch can tell the person; a choice of filtered is not the default.
func TestNothingChosenIsFilteredByDefault(t *testing.T) {
	root, project := filepath.Join(t.TempDir(), "network"), t.TempDir()
	preview, err := PreviewAdmission(root, project, nil, Admission{})
	if err != nil || preview.Mode != egress.Filtered || !preview.Default || preview.Pending != nil {
		t.Fatalf("an unconfigured project previewed %+v, %v; want filtered by default", preview, err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the preview created authority", err)
	}
	operator := []egress.Input{{Rules: []egress.Rule{rule("docs.example.com")}, Origin: egress.Origin{Kind: "operator", Name: "allow-domain"}}}
	for name, input := range map[string]Admission{
		"invocation":      {InvocationMode: admissionMode(egress.Filtered)},
		"host preference": {HostPreference: admissionMode(egress.Filtered)},
		"project mode":    {ProjectMode: admissionMode(egress.Filtered)},
		"operator rule":   {Operator: operator},
	} {
		preview, err := PreviewAdmission(root, project, nil, input)
		if err != nil || preview.Mode != egress.Filtered || preview.Default {
			t.Errorf("%s: previewed %+v, %v; a chosen mode is not the default", name, preview, err)
		}
	}
	s, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := approve(s, project, egress.Filtered, nil, nil); err != nil {
		t.Fatal(err)
	}
	if preview, err := PreviewAdmission(root, project, nil, Admission{}); err != nil || preview.Mode != egress.Filtered || preview.Default {
		t.Errorf("an approved project previewed %+v, %v; the remembered approval chose the mode", preview, err)
	}
}

func TestAdmissionRejectsInvalidShadowedModesAndRuleConflicts(t *testing.T) {
	for _, value := range []egress.Mode{"", "OPEN", "Filtered", "unknown"} {
		for field := 0; field < 3; field++ {
			input := Admission{InvocationMode: admissionMode(egress.None)}
			switch field {
			case 0:
				input.InvocationMode = &value
			case 1:
				input.HostPreference = &value
			case 2:
				input.ProjectMode = &value
			}
			if got, err := input.resolveMode(nil); err == nil || got != "" {
				t.Fatal("invalid present mode became absence", input, got, err)
			}
		}
	}
	for _, operator := range []bool{false, true} {
		input := Admission{Requests: []egress.Rule{rule("example.com")}}
		if operator {
			input.Operator, input.Requests = []egress.Input{{Rules: input.Requests, Origin: egress.Origin{Kind: "operator"}}}, nil
		}
		if mode, err := input.resolveMode(nil); err != nil || mode != egress.Filtered {
			t.Fatal("rules did not imply filtered", mode, err)
		}
		// Rules never change a mode somebody chose. Whether a run may start with them is the
		// pending check's question for the project's rules, and the launcher's for its own flags.
		for _, mode := range []egress.Mode{egress.Open, egress.None} {
			for _, source := range []string{"invocation", "posture", "preference", "project"} {
				value := input
				var approval *Approval
				switch source {
				case "invocation":
					value.InvocationMode = &mode
				case "posture":
					approval = &Approval{Posture: mode}
				case "preference":
					value.HostPreference = &mode
				case "project":
					value.ProjectMode = &mode
				}
				if got, err := value.resolveMode(approval); err != nil || got != mode {
					t.Fatal("rules changed an explicit/stored mode", source, mode, got, err)
				}
				pending, err := value.pendingApproval(approval)
				if err != nil {
					t.Fatal(err)
				}
				// Only a one-off open or offline run sets the project's rules aside; every other
				// source leaves them a request that still needs a human, as an unapproved open is.
				want := source != "invocation" && (!operator || source == "project" && mode == egress.Open)
				if source == "preference" && mode == egress.None {
					want = false // COOP_EGRESS=offline uses no rules, so it asks for nothing
				}
				if (pending != nil) != want {
					t.Fatalf("%s %s: pending = %q, want pending %v", source, mode, pending.Sentence(), want)
				}
			}
		}
	}
}

// A one-off --egress open or offline does not use the project's rules, so they are not a reason
// to refuse it, and nothing is captured for them. A withdrawal still stops everything but offline.
func TestOneOffOpenOrOfflineSetsTheProjectRulesAside(t *testing.T) {
	root, project := filepath.Join(t.TempDir(), "network"), t.TempDir()
	requests := []egress.Rule{rule("docs.example.com")}
	for _, mode := range []egress.Mode{egress.Open, egress.None} {
		preview, err := PreviewAdmission(root, project, nil, Admission{InvocationMode: &mode, Requests: requests})
		if err != nil || preview.Mode != mode || preview.Pending != nil || preview.Default {
			t.Fatalf("--egress %s previewed %s (pending %q, default %v), %v; want %s with nothing pending",
				mode.Word(), preview.Mode, preview.Pending.Sentence(), preview.Default, err, mode)
		}
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a one-off open or offline preview created authority", err)
	}
	s, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	open := egress.Open
	if snapshot, err := s.Admit(project, Admission{InvocationMode: &open, Requests: requests}); err == nil {
		t.Fatalf("an open capture carried the project's rules: %+v", snapshot)
	}
	if err := approve(s, project, egress.Filtered, requests, nil); err != nil {
		t.Fatal(err)
	}
	record, err := s.ApprovalAt(project)
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := s.Forget(t.Context(), record); err != nil || !removed {
		t.Fatal("the approval was not withdrawn", removed, err)
	}
	for mode, pending := range map[egress.Mode]bool{egress.Open: true, egress.None: false} {
		preview, err := PreviewAdmission(root, project, nil, Admission{InvocationMode: &mode, Requests: requests})
		if err != nil || (preview.Pending != nil) != pending {
			t.Fatalf("withdrawn project under --egress %s: pending %q, %v; want pending %v", mode.Word(), preview.Pending.Sentence(), err, pending)
		}
	}
}

func TestAdmitKeepsPostureWithoutRewritingOrRecapturing(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	for _, input := range []Admission{
		{}, // deleting every repo request does not reset posture
		{HostPreference: admissionMode(egress.Open), ProjectMode: admissionMode(egress.Open)},
	} {
		got, err := s.Admit(project, input)
		if err != nil || got.Mode != egress.Filtered || len(got.Grants) != 0 {
			t.Fatal("removed requests changed posture or retained deleted grants", got, err)
		}
	}
	for _, input := range []Admission{
		{InvocationMode: admissionMode(egress.Open)},
		{InvocationMode: admissionMode(egress.None)},
	} {
		if _, err := s.Admit(project, input); err != nil {
			t.Fatal(err)
		}
		approval, err := s.Approval(project)
		if err != nil || approval.Posture != egress.Filtered || len(approval.Envelope) != 1 {
			t.Fatal("invocation override rewrote approval", approval, err)
		}
	}
	snapshot, err := s.Admit(project, Admission{Requests: []egress.Rule{rule("example.com")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := approve(s, project, egress.None, nil, nil); err != nil {
		t.Fatal(err)
	}
	old, err := s.LoadSnapshot(project, snapshot.Fingerprint)
	if err != nil || old.Mode != egress.Filtered || !old.Domain("example.com", 443).Allowed {
		t.Fatal("new posture retroactively changed frozen capture", old, err)
	}
}

func TestAdmitUsesOneApprovalForModeAndEnvelope(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	requests := []egress.Rule{rule("example.com")}
	if err := approve(s, project, egress.Filtered, requests, nil); err != nil {
		t.Fatal(err)
	}
	changed := false
	s.afterPublish = func(string) error {
		if !changed {
			changed = true
			if err := approve(s, project, egress.None, nil, nil); err != nil {
				return err
			}
		}
		return nil
	}
	bundle := egress.Bundle{Provider: "model", Client: egress.ClientCLI, Version: "1", Backend: "direct", AuthMode: "key"}
	got, err := s.Admit(project, Admission{Requests: requests, Bundles: []egress.Bundle{bundle}})
	if err != nil || !changed || got.Mode != egress.Filtered || !got.Domain("example.com", 443).Allowed {
		t.Fatal("capture combined different approval generations", got, changed, err)
	}
	current, err := s.Admit(project, Admission{})
	if err != nil || current.Mode != egress.None {
		t.Fatal("subsequent capture ignored the new posture", current, err)
	}
}

func TestAdmitFailsClosedWithoutUsableAuthority(t *testing.T) {
	for _, failure := range []string{"corrupt-approval", "missing-key", "unapproved"} {
		t.Run(failure, func(t *testing.T) {
			s, project := openStore(t), t.TempDir()
			if err := approve(s, project, egress.Filtered, nil, nil); err != nil {
				t.Fatal(err)
			}
			input := Admission{}
			switch failure {
			case "corrupt-approval":
				id, err := s.projectID(project)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(s.Path(), "approval-"+id+".json"), []byte("invalid"), 0600); err != nil {
					t.Fatal(err)
				}
			case "missing-key":
				if err := os.Remove(filepath.Join(s.Path(), "owner.key")); err != nil {
					t.Fatal(err)
				}
			case "unapproved":
				input.Requests = []egress.Rule{rule("example.com")}
			}
			got, err := s.Admit(project, input)
			if err == nil || got.Fingerprint != "" || got.Mode != "" || len(got.Grants) != 0 {
				t.Fatal("failure returned usable authority", got, err)
			}
		})
	}
}

func TestPreviewFailsClosedWhenProjectMarkerOutlivesAuthorityStore(t *testing.T) {
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, ProjectApprovalMarker), []byte("orphaned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, root := range map[string]string{
		"missing store": filepath.Join(t.TempDir(), "network"),
		"keyless store": filepath.Join(t.TempDir(), "network"),
	} {
		t.Run(name, func(t *testing.T) {
			if name == "keyless store" {
				if err := os.Mkdir(root, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := PreviewAdmission(root, project, nil, Admission{}); err == nil || !strings.Contains(err.Error(), "private authority store is missing") {
				t.Fatalf("PreviewAdmission = %v, want orphaned-marker refusal", err)
			}
		})
	}
}

// A marker exactly as Coop writes it names an anchor in a store that is gone, so it grants nothing
// and the project waits for an approval. The preview writes nothing: the marker stays.
func TestPreviewAsksForApprovalWhenCoopsOwnMarkerOutlivedItsStore(t *testing.T) {
	project := t.TempDir()
	marker := filepath.Join(project, ProjectApprovalMarker)
	body := projectAnchorBody(strings.Repeat("a", 64), strings.Repeat("b", 32))
	if err := os.WriteFile(marker, body, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, root := range map[string]string{
		"missing store": filepath.Join(t.TempDir(), "network"),
		"keyless store": filepath.Join(t.TempDir(), "network"),
	} {
		t.Run(name, func(t *testing.T) {
			if name == "keyless store" {
				if err := os.Mkdir(root, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// It waits for an approval in every mode, as it does where the store has a key.
			open := egress.Open
			for _, input := range []Admission{{}, {InvocationMode: &open}} {
				preview, err := PreviewAdmission(root, project, nil, input)
				if err != nil || preview.Pending == nil {
					t.Fatalf("PreviewAdmission(%+v) = %+v, %v, want a pending approval", input, preview, err)
				}
			}
			if now, err := os.ReadFile(marker); err != nil || string(now) != string(body) {
				t.Fatalf("the preview changed the marker: %q, %v", now, err)
			}
		})
	}
	// A link in the marker's place is not Coop's file, whatever it points at.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, marker); err != nil {
		t.Fatal(err)
	}
	if _, err := PreviewAdmission(filepath.Join(t.TempDir(), "network"), project, nil, Admission{}); err == nil {
		t.Fatal("a linked marker was accepted")
	}
}

func TestAdmitNoneHasNoProviderExceptionAndPersistenceFailureReturnsNoCapture(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	bundle := egress.Bundle{Provider: "model", Client: egress.ClientCLI, Version: "1", Backend: "direct", AuthMode: "key", Core: []egress.Rule{rule("example.com")}}
	got, err := s.Admit(project, Admission{InvocationMode: admissionMode(egress.None), Bundles: []egress.Bundle{bundle}})
	if err != nil || len(got.Grants) != 0 || len(got.Dependencies) != 0 {
		t.Fatal("none admitted a provider exception", got, err)
	}
	s.afterPublish = func(string) error { return errors.New("fixture storage failure") }
	if got, err = s.Admit(project, Admission{}); err == nil || got.Fingerprint != "" {
		t.Fatal("a failed capture returned authority", got, err)
	}
	s.afterPublish = nil
	if got, err := s.Admit(project, Admission{}); err != nil || got.Fingerprint == "" {
		t.Fatal("capture did not recover after storage recovered", got, err)
	}
}

// storeDigest is every byte of the owner-private tree, plus each entry's name and mode: the
// evidence a refusal wrote nothing at all — not an approval, not a snapshot, not a key.
func storeDigest(t *testing.T, path string) string {
	t.Helper()
	sum := sha256.New()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(path, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(sum, "%s\x00%o\x00%d\x00", entry.Name(), info.Mode().Perm(), len(data))
		sum.Write(data)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// Admit publishes the authority it compiled. A request outside the approved envelope gets none, and
// refusing costs nothing: admitting must never be the act that widens or remembers anything.
func TestAdmitPublishesItsCaptureAndARefusalWritesNothing(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	requests := []egress.Rule{rule("example.com")}
	if err := approve(s, project, egress.Filtered, requests, nil); err != nil {
		t.Fatal(err)
	}
	bundle := egress.Bundle{Provider: "model", Client: egress.ClientCLI, Version: "1", Backend: "direct", AuthMode: "key", Core: []egress.Rule{rule("api.example.net")}}
	input := Admission{Requests: requests, Bundles: []egress.Bundle{bundle}}

	before := storeDigest(t, s.Path())
	admitted, err := s.Admit(project, input)
	if err != nil || admitted.Mode != egress.Filtered || !admitted.Domain("example.com", 443).Allowed {
		t.Fatalf("admit = %+v, %v; want the filtered authority", admitted, err)
	}
	if _, err := s.LoadSnapshot(project, admitted.Fingerprint); err != nil {
		t.Fatalf("admitted snapshot is not retrievable: %v", err)
	}
	if storeDigest(t, s.Path()) == before {
		t.Fatal("admit published nothing")
	}

	refused := storeDigest(t, s.Path())
	widened := Admission{Requests: append(slices.Clone(requests), rule("elsewhere.example")), Bundles: input.Bundles}
	if got, err := s.Admit(project, widened); !refusedWith(err, "more than you approved") || got.Fingerprint != "" {
		t.Fatalf("unapproved admit = %+v, %v; want a refusal with no authority", got, err)
	}
	if storeDigest(t, s.Path()) != refused {
		t.Fatal("a refused admit wrote host state")
	}
}
