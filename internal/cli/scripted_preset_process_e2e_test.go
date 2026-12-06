//go:build providere2e

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/consult"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/testutil/liveprovider"
)

func TestProviderScriptedPresetCompositionMatrix(t *testing.T) {
	suite := newDirectProcessSuite(t)
	providers := agents.Names()
	for _, lead := range providers {
		t.Run(lead, func(t *testing.T) {
			presetName := "composition-" + lead
			leadTarget := compositionTarget(lead, "lead")
			roleTargets := make(map[string]agents.Target, len(providers))
			roles := make([]preset.Role, 0, len(providers))
			for _, provider := range providers {
				target := compositionTarget(provider, "role")
				roleTargets[provider] = target
				roles = append(roles, preset.Role{
					Name: compositionRole(provider), Mode: preset.ModeConsult, Targets: []agents.Target{target},
					PromptText: "You are " + compositionRole(provider) + " in the deterministic preset composition matrix.",
				})
			}
			personas := writePresetRolePreset(t, suite.layout.Repo, presetName, leadTarget, roles)
			baseline, err := liveprovider.SnapshotRepository(suite.layout)
			if err != nil {
				t.Fatal(err)
			}
			var calls []consultCallSpec
			var steps []consultStepSpec
			var replies []string
			var members []string
			for _, provider := range providers {
				role := compositionRole(provider)
				question := "composition question from " + lead + " to " + provider
				reply := "composition reply from " + provider + " to " + lead
				members = append(members, role)
				calls = append(calls, consultCallSpec{Target: role, Mode: "fresh", Prompt: question, ExitCode: 0})
				steps = append(steps, consultPairStep(roleTargets[provider], "fresh", "usable", consultPersonaPrompt(personas[role], question), reply))
				replies = append(replies, reply)
			}

			result, trace := suite.session(t, []string{presetName}, consultProcessScenario(lead, providers, calls, steps))
			if result.Err != nil || result.ExitCode != 0 {
				t.Fatalf("preset composition %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", lead, result.ExitCode, result.Err, result.Stdout, result.Stderr, readProcessFile(t, suite.layout.Trace))
			}
			for _, reply := range replies {
				if !strings.Contains(result.Stdout, reply) {
					t.Errorf("preset composition %s missing reply %q\nstdout:\n%s", lead, reply, result.Stdout)
				}
			}
			after, err := liveprovider.VerifyRepository(suite.layout, baseline)
			if err != nil {
				t.Fatal(err)
			}
			if !baseline.Equal(after) {
				t.Fatal("preset composition changed the writable repository")
			}

			run := oneProcessEvent(t, trace, "runtime", "run")
			assertPresetCompositionRun(t, suite, run, leadTarget, roleTargets, members)
			starts := processEvents(trace, "peer", "start")
			if len(starts) != len(steps) {
				t.Fatalf("preset composition %s started %d roles, want %d", lead, len(starts), len(steps))
			}
			for index, start := range starts {
				want := steps[index]
				if start.Consult == nil || start.Consult.Step != index || start.Consult.Provider != want.Provider ||
					start.Consult.Model != want.Model || start.Consult.Effort != want.Effort ||
					start.Consult.PromptHash != processTraceValue(want.Prompt) {
					t.Errorf("preset role start %d = %#v, want %#v", index, start.Consult, want)
					continue
				}
				wantArgv := consultFreshTraceArgv(want.Provider, want.Model, want.Effort, want.Prompt, start.Consult.SessionHash)
				if !reflect.DeepEqual(start.Argv, wantArgv) {
					t.Errorf("preset role %d argv = %q, want %q", index, start.Argv, wantArgv)
				}
			}
			for _, member := range members {
				assertConsultStateSecure(t, suite, member, true)
			}
			for _, event := range trace {
				if event.PID > 0 {
					awaitProcessGone(t, event.PID)
				}
			}
		})
	}
}

func TestProviderScriptedPresetExplicitPeerAndRoleIdentities(t *testing.T) {
	suite := newDirectProcessSuite(t)
	lead, peer := suite.providers[0], suite.providers[1]
	name := "peer-and-roles"
	leadTarget := compositionTarget(lead, "mixed-lead")
	peerTarget := compositionTarget(peer, "explicit-peer")
	roleTargets := map[string]agents.Target{
		"analyst": compositionTarget(peer, "analyst"),
		"critic":  compositionTarget(peer, "critic"),
	}
	personas := writePresetRolePreset(t, suite.layout.Repo, name, leadTarget, []preset.Role{
		{Name: "analyst", Mode: preset.ModeConsult, Targets: []agents.Target{roleTargets["analyst"]}, PromptText: "Deterministic analyst persona."},
		{Name: "critic", Mode: preset.ModeConsult, Targets: []agents.Target{roleTargets["critic"]}, PromptText: "Deterministic critic persona."},
	})
	calls := []consultCallSpec{
		{Target: peer, Mode: "fresh", Prompt: "explicit peer question", ExitCode: 0},
		{Target: "analyst", Mode: "fresh", Prompt: "analyst question", ExitCode: 0},
		{Target: "critic", Mode: "fresh", Prompt: "critic question", ExitCode: 0},
	}
	steps := []consultStepSpec{
		consultPairStep(peerTarget, "fresh", "usable", calls[0].Prompt, "explicit peer reply"),
		consultPairStep(roleTargets["analyst"], "fresh", "usable", consultPersonaPrompt(personas["analyst"], calls[1].Prompt), "analyst reply"),
		consultPairStep(roleTargets["critic"], "fresh", "usable", consultPersonaPrompt(personas["critic"], calls[2].Prompt), "critic reply"),
	}
	result, trace := suite.session(t, []string{name, "--peer", peerTarget.String()}, consultProcessScenario(lead, suite.providers, calls, steps))
	if result.Err != nil || result.ExitCode != 0 {
		t.Fatalf("mixed preset = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr, readProcessFile(t, suite.layout.Trace))
	}
	starts := processEvents(trace, "peer", "start")
	if len(starts) != len(steps) {
		t.Fatalf("mixed preset peer starts = %d, want %d", len(starts), len(steps))
	}
	for index, start := range starts {
		want := steps[index]
		if start.Consult == nil || start.Consult.Provider != peer || start.Consult.Model != want.Model ||
			start.Consult.Effort != want.Effort || start.Consult.PromptHash != processTraceValue(want.Prompt) {
			t.Errorf("mixed preset step %d = %#v, want %#v", index, start.Consult, want)
		}
	}
	if peerTarget.Model == roleTargets["analyst"].Model || peerTarget.Model == roleTargets["critic"].Model || roleTargets["analyst"].Model == roleTargets["critic"].Model {
		t.Fatal("mixed preset targets must use three distinct models on the shared provider")
	}
	run := oneProcessEvent(t, trace, "runtime", "run")
	assertPresetMixedRoleWiring(t, suite, run, leadTarget, peer, peerTarget, roleTargets)
}

// A native role runs inside the lead's own session under every pinned provider: the launch renders
// it in that client's format and mounts it where that client loads agents from — never as a consult.
func TestProviderScriptedNativeRoleRunsInEveryProvidersSession(t *testing.T) {
	suite := newDirectProcessSuite(t)
	for _, provider := range suite.providers {
		t.Run(provider, func(t *testing.T) {
			ag, _ := agents.Get(provider)
			support := ag.NativeSubagents()
			if support.Render == nil {
				t.Fatalf("%s hosts no native roles", provider)
			}
			name := "native-" + provider
			target := agents.Target{Provider: provider, Model: "composition-native-" + provider}
			if support.NoModel { // the lead picks the model when it calls the subagent
				target.Model = ""
			}
			writePresetRolePreset(t, suite.layout.Repo, name, compositionTarget(provider, "native-lead"), []preset.Role{{
				Name: "thinker", Mode: preset.ModeNative, Targets: []agents.Target{target},
				PromptText: "Deterministic native persona.",
			}})
			result, trace := suite.session(t, []string{name}, processScenario(provider, nil, 0, ""))
			if result.Err != nil || result.ExitCode != 0 {
				t.Fatalf("native %s role = exit %d err %v\nstdout:\n%s\nstderr:\n%s", provider, result.ExitCode, result.Err, result.Stdout, result.Stderr)
			}
			run := oneProcessEvent(t, trace, "runtime", "run")
			agentsDir := "<container>/home/node/" + support.HomeDir
			native := 0
			for _, mount := range run.Run.Mounts {
				if mount.Target == agentsDir {
					native++
				}
				if strings.Contains(mount.Target, "/.coop/consult/") {
					t.Fatalf("a native %s role was wired as a consult: %#v", provider, mount)
				}
			}
			if native != 1 {
				t.Fatalf("native %s agents dir %s mounted %d times: %#v", provider, agentsDir, native, run.Run.Mounts)
			}
		})
	}
}

// A lead of another provider cannot host a native role, so the launch refuses by name before the
// runtime starts anything — where it once ran the role as a read-only consult nobody declared.
func TestProviderScriptedNativeRoleRefusesALeadThatCannotHostIt(t *testing.T) {
	suite := newDirectProcessSuite(t)
	lead, nativeProvider := suite.providers[0], suite.providers[1]
	name := "native-elsewhere"
	dir := filepath.Join(suite.layout.Repo, ".agent", "presets", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("lead: {agent: %s}\nroles:\n  thinker:\n    mode: native\n    agent: %s:composition-native-%s\n",
		compositionTarget(lead, "refused-lead").String(), nativeProvider, nativeProvider)
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	result, trace := suite.run(t, []string{name}, processScenario(lead, nil, 0, ""))
	want := fmt.Sprintf("thinker is a native %s subagent, but %s can lead this preset too", nativeProvider, lead)
	if result.ExitCode == 0 || !strings.Contains(result.Stderr, want) {
		t.Fatalf("a lead that cannot host the native role = exit %d\nstderr:\n%s", result.ExitCode, result.Stderr)
	}
	if runs := processEvents(trace, "runtime", "run"); len(runs) != 0 {
		t.Fatalf("the refused preset reached the runtime: %#v", runs)
	}
}

// A preset's lead takes -p as a direct launch does, so a Codex lead runs one prompt through exec.
func TestProviderScriptedPresetLeadRunsOnePrompt(t *testing.T) {
	suite := newDirectProcessSuite(t)
	name, provider := "one-prompt-lead", "codex"
	lead := compositionTarget(provider, "one-prompt")
	dir := filepath.Join(suite.layout.Repo, ".agent", "presets", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(fmt.Sprintf("lead: {agent: [%s]}\n", lead.String())), 0o600); err != nil {
		t.Fatal(err)
	}
	// The suite runs offline, where a one-prompt run cannot reach its provider and every client waits
	// for ever. The preset's -p reaches its lead as codex exec, so Coop refuses it before any box.
	result, trace := suite.run(t, []string{name, "-p", "fixture prompt"}, processScenario(provider, nil, 0, ""))
	if result.ExitCode != 1 || !strings.Contains(result.Stderr, "Codex cannot answer a prompt offline") {
		t.Fatalf("offline preset -p = exit %d err %v\nstderr:\n%s", result.ExitCode, result.Err, result.Stderr)
	}
	if runs := processEvents(trace, "runtime", "run"); len(runs) != 0 {
		t.Fatalf("offline preset -p started %d boxes, want none", len(runs))
	}
	assertProcessTraceGone(t, trace)
}

func TestProviderScriptedPresetTerminalPinsFirstLeadRung(t *testing.T) {
	suite := newDirectProcessSuite(t)
	first, second, roleProvider := suite.providers[0], suite.providers[1], suite.providers[2]
	name := "terminal-first-rung"
	firstTarget := compositionTarget(first, "first-rung")
	secondTarget := compositionTarget(second, "second-rung")
	roleTarget := compositionTarget(roleProvider, "terminal-role")
	dir := filepath.Join(suite.layout.Repo, ".agent", "presets", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("lead: {agent: [%s, %s]}\nroles:\n  critic:\n    mode: consult\n    agent: %s\n", firstTarget.String(), secondTarget.String(), roleTarget.String())
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	question := "terminal rung question"
	step := consultPairStep(roleTarget, "fresh", "usable", question, "terminal rung reply")
	result, trace := suite.session(t, []string{name}, consultProcessScenario(first, suite.providers,
		[]consultCallSpec{{Target: "critic", Mode: "fresh", Prompt: question, ExitCode: 0}}, []consultStepSpec{step}))
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, "terminal rung reply") {
		t.Fatalf("terminal first rung = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr, readProcessFile(t, suite.layout.Trace))
	}
	runs := processEvents(trace, "runtime", "run")
	if len(runs) != 1 || runs[0].Run == nil || runs[0].Run.Provider != first {
		t.Fatalf("terminal preset runtime runs = %#v, want only %s", runs, first)
	}
	wantArgv := processTraceArgv(directExpectedArgv(directProviderContracts[first], firstTarget.Model, firstTarget.Effort, nil))
	if !reflect.DeepEqual(runs[0].Run.ProviderArgv, wantArgv) {
		t.Errorf("terminal first-rung argv = %q, want %q", runs[0].Run.ProviderArgv, wantArgv)
	}
	if got := processEnvironmentValue(runs[0].Run.Environment, "COOP_CONSULT_CRITIC_TARGETS"); got != roleTarget.String() {
		t.Fatalf("critic target environment = %q, want %q", got, roleTarget)
	}
	consultMounted := 0
	for _, mount := range runs[0].Run.Mounts {
		if mount.Target == "<container>"+consult.ConsultWrapperPath {
			if !mount.ReadOnly || !recordedGeneratedMountPath(mount.Source) {
				t.Fatalf("unsafe critic wrapper: %+v", mount)
			}
			consultMounted++
		}
	}
	if consultMounted != 1 {
		t.Fatal("critic has no fixture-owned read-only consult wrapper")
	}
	starts := processEvents(trace, "peer", "start")
	if len(starts) != 1 || starts[0].Consult == nil || starts[0].Consult.Provider != roleProvider || starts[0].Consult.Model != roleTarget.Model || starts[0].Consult.Effort != roleTarget.Effort || starts[0].Consult.PromptHash != processTraceValue(question) {
		t.Fatalf("critic attempt = %+v", starts)
	}
	assertProcessTraceGone(t, trace)
}

func compositionRole(provider string) string { return "role-" + provider }

func compositionTarget(provider, purpose string) agents.Target {
	raw := provider + ":composition-" + purpose + "-" + provider
	if effort := directLabelEffort(provider); effort != "" {
		raw += "/" + effort
	}
	target, err := agents.ParseTarget(raw)
	if err != nil {
		panic(err)
	}
	return target
}

func writePresetRolePreset(t *testing.T, repo, name string, lead agents.Target, roles []preset.Role) map[string]string {
	t.Helper()
	dir := filepath.Join(repo, ".agent", "presets", name)
	rolesDir := filepath.Join(dir, "roles")
	if err := os.MkdirAll(rolesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var body strings.Builder
	fmt.Fprintf(&body, "lead: {agent: %s}\nroles:\n", lead.String())
	for index := range roles {
		role := &roles[index]
		if len(role.Targets) != 1 {
			t.Fatalf("fixture role %q needs exactly one target", role.Name)
		}
		fmt.Fprintf(&body, "  %s:\n    mode: %s\n    agent: %s\n    prompt: roles/%s.md\n", role.Name, role.Mode, role.Targets[0].String(), role.Name)
		if err := os.WriteFile(filepath.Join(rolesDir, role.Name+".md"), []byte(role.PromptText+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := preset.Load(repo, "", name)
	if err != nil {
		t.Fatal(err)
	}
	personas := make(map[string]string, len(loaded.Roles))
	for index := range loaded.Roles {
		personas[loaded.Roles[index].Name] = preset.ConsultBody(&loaded.Roles[index])
	}
	return personas
}

func processEnvironment(environment []processEnv) map[string]processEnv {
	values := make(map[string]processEnv, len(environment))
	for _, item := range environment {
		values[item.Name] = item
	}
	return values
}

func assertPresetMixedRoleWiring(t *testing.T, suite *directProcessSuite, event *processTrace, lead agents.Target, peer string, peerTarget agents.Target, roles map[string]agents.Target) {
	t.Helper()
	if event.Run == nil {
		t.Fatal("mixed preset runtime trace has no run")
	}
	wantLeadArgv := processTraceArgv(directExpectedArgv(directProviderContracts[lead.Provider], lead.Model, lead.Effort, nil))
	if event.Run.Provider != lead.Provider || !reflect.DeepEqual(event.Run.ProviderArgv, wantLeadArgv) {
		t.Fatalf("mixed preset lead = %s %q, want %s %q", event.Run.Provider, event.Run.ProviderArgv, lead.Provider, wantLeadArgv)
	}
	values := processEnvironment(event.Run.Environment)
	peerKey := strings.ToUpper(strings.ReplaceAll(peer, "-", "_"))
	if values["COOP_PEER_MODEL_"+peerKey].Value != peerTarget.Model || values["COOP_PEER_EFFORT_"+peerKey].Value != peerTarget.Effort {
		t.Errorf("explicit peer target env = model %#v effort %#v", values["COOP_PEER_MODEL_"+peerKey], values["COOP_PEER_EFFORT_"+peerKey])
	}
	for role, target := range roles {
		key := strings.ToUpper(strings.ReplaceAll(role, "-", "_"))
		if values["COOP_CONSULT_"+key+"_TARGETS"].Value != target.String() {
			t.Errorf("mixed role %s target = %#v, want %s", role, values["COOP_CONSULT_"+key+"_TARGETS"], target.String())
		}
	}
	credentials := map[string]int{}
	for _, mount := range event.Run.Mounts {
		for _, provider := range suite.providers {
			want := processNativeHome(t, suite.layout, provider, "personal", suite.layout.Repo)
			if mount.Source == want {
				credentials[provider]++
			}
		}
	}
	if credentials[lead.Provider] != 1 || credentials[peer] != 1 {
		t.Fatalf("mixed preset credential scope = %#v, want only %s and %s once", credentials, lead.Provider, peer)
	}
	for _, provider := range suite.providers {
		if provider != lead.Provider && provider != peer && credentials[provider] != 0 {
			t.Errorf("mixed preset mounted out-of-scope %s credentials", provider)
		}
	}
}

func assertPresetCompositionRun(t *testing.T, suite *directProcessSuite, event *processTrace, lead agents.Target, roles map[string]agents.Target, members []string) {
	t.Helper()
	if event.Run == nil {
		t.Fatal("preset composition runtime trace has no run")
	}
	wantLeadArgv := processTraceArgv(directExpectedArgv(directProviderContracts[lead.Provider], lead.Model, lead.Effort, nil))
	if event.Run.Provider != lead.Provider || !reflect.DeepEqual(event.Run.ProviderArgv, wantLeadArgv) {
		t.Fatalf("preset lead = %s %q, want %s %q", event.Run.Provider, event.Run.ProviderArgv, lead.Provider, wantLeadArgv)
	}
	values := processEnvironment(event.Run.Environment)
	if values["COOP_PRIMARY"].Value != lead.Provider {
		t.Fatalf("preset primary = %#v, want %s", values["COOP_PRIMARY"], lead.Provider)
	}
	wrapperCount := 0
	personaCount := make(map[string]int, len(members))
	credentialCount := make(map[string]int, len(suite.providers))
	for _, mount := range event.Run.Mounts {
		if mount.Target == "<container>"+consult.ConsultWrapperPath && mount.ReadOnly {
			wrapperCount++
		}
		for _, member := range members {
			if mount.Target == "<container>/home/node/.coop/consult/"+member+".md" && mount.ReadOnly {
				personaCount[member]++
			}
		}
		for _, provider := range suite.providers {
			want := processNativeHome(t, suite.layout, provider, "personal", suite.layout.Repo)
			if mount.Source == want && mount.Target == "<container>/home/node/"+agents.HomeDir(provider) && !mount.ReadOnly {
				credentialCount[provider]++
			}
		}
	}
	if wrapperCount != 1 {
		t.Errorf("preset consult wrapper mounts = %d, want 1", wrapperCount)
	}
	for _, provider := range suite.providers {
		role := compositionRole(provider)
		key := strings.ToUpper(strings.ReplaceAll(role, "-", "_"))
		if values["COOP_CONSULT_"+key+"_TARGETS"].Value != roles[provider].String() {
			t.Errorf("%s target env = %#v, want %s", role, values["COOP_CONSULT_"+key+"_TARGETS"], roles[provider].String())
		}
		if personaCount[role] != 1 {
			t.Errorf("%s persona mounts = %d, want 1", role, personaCount[role])
		}
		if credentialCount[provider] != 1 {
			t.Errorf("%s credential mounts = %d, want 1", provider, credentialCount[provider])
		}
	}
	if leadRole := roles[lead.Provider]; leadRole.Model == lead.Model || leadRole.Effort != lead.Effort {
		t.Errorf("same-provider lead/role targets did not preserve distinct models with the same effort: lead=%s role=%s", lead.String(), leadRole.String())
	}
}
