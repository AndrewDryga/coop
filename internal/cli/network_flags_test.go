package cli

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestExtractNetworkFlagsPreservesPresenceAndSeparator(t *testing.T) {
	args := []string{"--egress=filtered", "--allow-domain", "EXAMPLE.com.", "--peer", "codex", "--egress-rules", "rules.yaml", "--allow-domain=api.example.com", "--", "--egress", "open"}
	before := slices.Clone(args)
	flags, rest, err := extractNetworkFlags("coop run", args)
	if err != nil || flags.Mode == nil || *flags.Mode != egress.Filtered || flags.RulesFile != "rules.yaml" || !slices.Equal(flags.Domains, []string{"example.com", "api.example.com"}) {
		t.Fatalf("flags %#v: %v", flags, err)
	}
	if !slices.Equal(rest, []string{"--peer", "codex", "--", "--egress", "open"}) || !slices.Equal(args, before) {
		t.Fatalf("separator or input changed: rest %q input %q", rest, args)
	}
	for _, test := range []struct {
		args []string
		mode *egress.Mode
	}{{nil, nil}, {[]string{"--allow-domain", "example.com"}, nil}} {
		got, _, err := extractNetworkFlags("coop run", test.args)
		if err != nil || got.Mode != test.mode {
			t.Fatal("parser inferred posture", got, err)
		}
	}
	input := flags.admission()
	if input.InvocationMode == nil || *input.InvocationMode != egress.Filtered || input.RulesFile != "rules.yaml" ||
		!slices.Equal(input.Domains, []string{"example.com", "api.example.com"}) {
		t.Fatalf("admission lost the invocation-only request: %#v", input)
	}
}

// Every launch says offline for no network — the word .agent/project.yaml and COOP_EGRESS use.
// The internal none is refused like a typo, and the refusal names the word to use instead.
func TestEgressFlagSaysOffline(t *testing.T) {
	flags, _, err := extractNetworkFlags("coop run", []string{"--egress", "offline"})
	if err != nil || flags.Mode == nil || *flags.Mode != egress.None {
		t.Fatalf("--egress offline = %#v, %v; want the internal none", flags, err)
	}
	forwarded, err := flags.args()
	if err != nil || !slices.Equal(forwarded, []string{"--egress", "offline"}) {
		t.Fatalf("forwarded = %q, %v; a re-executed worker must parse what the person typed", forwarded, err)
	}
	for _, args := range [][]string{{"--egress", "none"}, {"--egress=none"}} {
		_, _, err := extractNetworkFlags("coop run", args)
		if usage := asUsage(err); usage == nil || !strings.Contains(usage.Cause, "offline") {
			t.Errorf("%q refusal = %v, want one naming offline", args, err)
		}
	}
}

func TestExtractNetworkFlagsRejectsAmbiguousInput(t *testing.T) {
	for _, args := range [][]string{
		{"--egress"}, {"--egress="}, {"--egress", "--allow-domain", "example.com"}, {"--egress", "Filtered"}, {"--egress", "none"},
		{"--egress=open", "--egress=open"}, {"--egress-rules=a", "--egress-rules=b"},
		{"--allow-domain", "https://example.com"}, {"--allow-domain", "*.example.com"}, {"--allow-domain", "1.1.1.1"},
		{"--allow-domain="}, {"--egress-rules"}, {"--egress-rules="},
	} {
		_, _, err := extractNetworkFlags("coop run", args)
		if err == nil {
			t.Fatalf("accepted %q", args)
		}
		var usage *ui.UsageError // every launch flag is refused in the one shared block
		if !errors.As(err, &usage) {
			t.Errorf("%q refused outside the shared block: %v", args, err)
		}
	}
	args := make([]string, egress.MaxRules+1)
	for i := range args {
		args[i] = "--allow-domain=example.com"
	}
	if _, _, err := extractNetworkFlags("coop run", args); err == nil {
		t.Fatal("unbounded domain flags")
	}
}

// `coop loop` takes the same egress flags as every other launch, and its own
// grammar never sees them: an unrecognized argument there is a usage error.
func TestLoopTakesTheSameEgressFlags(t *testing.T) {
	args := []string{"claude", "--egress", "filtered", "--allow-domain", "example.com", "--max-tasks", "2"}
	flags, rest, err := extractNetworkFlags("coop run", args)
	if err != nil || flags.Mode == nil || *flags.Mode != egress.Filtered || !slices.Equal(flags.Domains, []string{"example.com"}) {
		t.Fatalf("loop egress flags = %#v: %v", flags, err)
	}
	if _, _, _, _, _, _, maxTasks, _, err := parseLoopArgs(rest, false); err != nil || maxTasks != 2 {
		t.Fatalf("loop grammar after stripping = (%d, %v), want the loop's own flags only", maxTasks, err)
	}
	if _, _, _, _, _, _, _, _, err := parseLoopArgs(args, false); err == nil {
		t.Fatal("the loop grammar accepted an egress flag it does not own")
	}
}

// A detached fork worker admits its OWN policy at its loop start, so the parent
// forwards the flags verbatim — with the rules file absolutized, since the worker
// starts in the parent repository.
func TestForkLoopForwardsTheEgressFlagsToItsWorker(t *testing.T) {
	fa, err := parseForkCreate([]string{"risky", "claude", "--loop", "-d", "--egress", "filtered", "--allow-domain", "example.com"})
	if err != nil {
		t.Fatalf("fork loop with egress flags: %v", err)
	}
	forwarded, err := fa.network.args()
	if err != nil || !slices.Equal(forwarded, []string{"--egress", "filtered", "--allow-domain", "example.com"}) {
		t.Fatalf("forwarded = %q: %v", forwarded, err)
	}
	rules, err := parseForkCreate([]string{"risky", "claude", "--loop", "--egress-rules", "rules.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	forwarded, err = rules.network.args()
	if err != nil {
		t.Fatal(err)
	}
	if len(forwarded) != 2 || !filepath.IsAbs(forwarded[1]) {
		t.Errorf("forwarded rules file = %q, want an absolute path", forwarded)
	}
	interactive, err := parseForkCreate([]string{"risky", "claude", "--egress", "filtered", "--allow-domain", "example.com"})
	if err != nil || interactive.network.Mode == nil || *interactive.network.Mode != egress.Filtered ||
		!slices.Equal(interactive.network.Domains, []string{"example.com"}) {
		t.Fatalf("interactive fork network flags = %#v, %v", interactive.network, err)
	}
}

// Rule flags only add to filtered access, so beside --egress open or offline on the same command line
// they are refused as they are parsed, as a usage error (exit 2) that says why and what to do. They
// used to reach the launch and fail there, with exit 1, unlike every other bad flag.
func TestRuleFlagsBesideOpenOrOfflineAreRefusedAsTheyAreParsed(t *testing.T) {
	for _, tc := range []struct {
		args       []string
		ruleFlag   string
		modeOption string
	}{
		{[]string{"--egress", "open", "--allow-domain", "example.com", "--", "true"}, "--allow-domain", "--egress open"},
		{[]string{"--allow-domain", "example.com", "--egress=offline"}, "--allow-domain", "--egress offline"},
		{[]string{"--egress-rules", "rules.yaml", "--egress", "open"}, "--egress-rules", "--egress open"},
	} {
		_, _, err := extractNetworkFlags("coop run", tc.args)
		usage := asUsage(err)
		if usage == nil || usage.ExitCode != 0 ||
			usage.Headline != `Cannot combine "`+tc.modeOption+`" and "`+tc.ruleFlag+`" in "coop run"` ||
			usage.Cause != tc.ruleFlag+" only adds to filtered access. Use --egress filtered, or leave out "+tc.ruleFlag+"." {
			t.Errorf("%q refused as %#v", tc.args, err)
		}
	}
	if flags, _, err := extractNetworkFlags("coop run", []string{"--egress", "filtered", "--allow-domain", "example.com"}); err != nil || len(flags.Domains) != 1 {
		t.Fatalf("filtered with a domain = %#v, %v", flags, err)
	}
}

// --allow-domain takes one exact hostname. A wildcard or a URL is told what to give instead, in
// plain words, with an example built from what was typed; other values keep the validator's reason.
func TestAllowDomainAsksForAnExactHostname(t *testing.T) {
	for _, tc := range []struct{ value, cause, example string }{
		{"*.example.com", "Give one exact hostname. For a wildcard, put the rule in a file and pass --egress-rules.", "docs.example.com"},
		{"https://example.com", "Give the hostname alone, without a scheme, port or path.", "example.com"},
		{"https://Docs.Example.com:8443/guide?x=1", "Give the hostname alone, without a scheme, port or path.", "docs.example.com"},
		{"example.com/guide", "Give the hostname alone, without a scheme, port or path.", "example.com"},
		{"example.com:443", "Give the hostname alone, without a scheme, port or path.", "example.com"},
		{"1.1.1.1", "Domain cannot be an IP address.", "docs.example.com"},
	} {
		_, _, err := extractNetworkFlags("coop run", []string{"--allow-domain", tc.value})
		usage := asUsage(err)
		if usage == nil || usage.Cause != tc.cause || len(usage.Rows) == 0 || usage.Rows[0] != [2]string{"Example:", "coop run --allow-domain " + tc.example} {
			t.Errorf("%q refused as %#v", tc.value, err)
		}
	}
}

// Advice a refusal gives must be a command Coop accepts: a rules file inside the project is refused,
// and coop run with no command is a missing argument.
func TestNetworkAdviceNamesCommandsCoopAccepts(t *testing.T) {
	if ex := networkFlagExample("coop run", "--egress-rules"); !strings.Contains(ex, "--egress-rules ~/") {
		t.Errorf("--egress-rules example = %q, want a file outside the project", ex)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, err := openNetRunEvidence("")
	if err == nil || !strings.Contains(err.Error(), "'coop shell --egress filtered'") {
		t.Errorf("no recorded run = %v, want it to suggest a coop shell that starts", err)
	}
}
