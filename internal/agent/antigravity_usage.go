package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

func (antigravityAgent) Usage() UsageSpec {
	return UsageSpec{Quota: antigravityUsageQuota, HistoryDirs: []string{antigravityState + "/brain"},
		Reports: usageReportSpec{format: reportBillingExport, label: "Gemini API", endpoint: "https://bigquery.googleapis.com/bigquery/v2/projects/",
			scope: func(s UsageReportSource) string { return "Project " + s.Project + "; selected Gemini/Vertex SKU IDs" }},
		HostHomes: func() []string { return nativeUsageHomes(".gemini", "", false) },
		HistoryFile: func(file string) bool {
			return path.Base(file) == "transcript_full.jsonl" && strings.HasSuffix(path.Dir(file), "/.system_generated/logs")
		}, HistoryCacheID: "antigravity", ParseHistory: antigravityUsageHistory, Price: antigravityUsagePrice,
	}
}

// antigravityUsageStep is one row of agy's full transcript. A model step (PLANNER_RESPONSE) records
// its model, with the effort suffix, and its tokens: fresh input, cached input, and output with
// thinking included.
type antigravityUsageStep struct {
	Index   *int64 `json:"step_index"`
	Type    string `json:"type"`
	Source  string `json:"source"`
	Model   string `json:"model"`
	Created string `json:"created_at"`
	Input   *int64 `json:"input_tokens"`
	Read    *int64 `json:"cache_read_tokens"`
	Output  *int64 `json:"output_tokens"`
}

// antigravityUsageHistory reads one conversation's transcript_full.jsonl. The conversation is the
// file's brain/<id> folder, which the reader does not see, so an event's ID is the transcript's
// first step time with the step index: stable across copies and repeated snapshots of one file.
func antigravityUsageHistory(reader io.Reader) (UsageHistory, error) {
	out := UsageHistory{Partial: true}
	conversation := ""
	readUsageLines(reader, func(line []byte) bool {
		var step antigravityUsageStep
		if json.Unmarshal(line, &step) != nil || step.Index == nil {
			return true
		}
		if conversation == "" {
			conversation = step.Created
		}
		if step.Type != "PLANNER_RESPONSE" || step.Source != "MODEL" || step.Model == "" || step.Input == nil || step.Output == nil {
			return true
		}
		event := UsageEvent{ID: conversation + ":" + strconv.FormatInt(*step.Index, 10), Model: step.Model, Time: usageReset(step.Created),
			Input: usageTokens(step.Input), Read: usageTokens(step.Read), Output: usageTokens(step.Output),
			WriteKnown: true, Approximate: true, ContextKnown: true}
		if conversation != "" && event.valid() {
			out.Events = append(out.Events, event)
		}
		return true
	})
	return out, nil
}

// antigravityModelFamily drops agy's effort suffix: gemini-3.8-flash-medium is billed as gemini-3.8-flash.
func antigravityModelFamily(model string) string {
	for _, effort := range []string{"-low", "-medium", "-high", "-xhigh", "-max"} {
		if family, ok := strings.CutSuffix(model, effort); ok {
			return family
		}
	}
	return model
}

// Standard text-token rates, https://aistudio.google.com/docs/pricing — 2026-10-01; Gemini 4
// 2026-12-12 (Argon is deprecated and bills as Carbon from 2026-12-15, at the same rates).
// Flash 3.6–3.8 bill at the published promotion through 2026-12-31, then at antigravityRatesFrom's.
// Gemini 4 cache writes cost 1.25x input from 2027-01-12, but agy's transcript counts them as fresh
// input, so the estimate bills them as input; the billing export has the exact cost.
var antigravityUsageRates = map[string]usageTariff{
	"gemini-4-carbon":       {Input: 4, Read: .2, Output: 20},
	"gemini-4-argon":        {Input: 4, Read: .2, Output: 20},
	"gemini-4-neon":         {Input: 3, Read: .15, Output: 15},
	"gemini-4-hydrogen":     {Input: 1.5, Read: .075, Output: 7.5},
	"gemini-3.8-flash":      {Input: .75, Read: .075, Output: 3.75},
	"gemini-3.7-flash":      {Input: .75, Read: .075, Output: 3.75},
	"gemini-3.6-flash":      {Input: .75, Read: .075, Output: 3.75},
	"gemini-3.5-flash":      {Input: 1.5, Read: .15, Output: 9},
	"gemini-3.5-flash-lite": {Input: .3, Read: .03, Output: 2.5},
	"gemini-3.1-pro":        {Input: 2, Read: .2, Output: 12, LongAt: 200001, LongInput: 2, LongOutput: 1.5},
}

// antigravityRatesFrom replaces a model's rate from a date on, so an event bills at the rate in
// force at its own time even when the 30-day estimate spans the change.
var antigravityRatesFrom = map[string]datedUsageTariff{
	"gemini-3.8-flash": antigravityFlashTariff,
	"gemini-3.7-flash": antigravityFlashTariff,
	"gemini-3.6-flash": antigravityFlashTariff,
}

var antigravityFlashTariff = datedUsageTariff{From: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	Rate: usageTariff{Input: 1.5, Read: .15, Output: 7.5}}

type datedUsageTariff struct {
	From time.Time
	Rate usageTariff
}

func antigravityUsagePrice(event UsageEvent) (float64, bool) {
	family := antigravityModelFamily(event.Model)
	rate, ok := antigravityUsageRates[family]
	if later, dated := antigravityRatesFrom[family]; dated && !event.Time.Before(later.From) {
		rate = later.Rate
	}
	if !ok {
		return 0, false
	}
	return rate.value(event)
}

func antigravityUsageQuota(ctx context.Context, input UsageQuotaInput) (UsageQuota, error) {
	if input.APIKey {
		return UsageQuota{Auth: "API key"}, nil
	}
	if input.Current == nil {
		return UsageQuota{}, ErrUsageSignIn
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return UsageQuota{}, errors.New("quota lookup requires a deadline")
	}
	state, _, err := input.Current(ctx, deadline)
	if err != nil {
		return UsageQuota{}, errors.New("credential refresh unavailable")
	}
	if state.Selection != antigravityOAuth || state.AccessToken == "" {
		return UsageQuota{}, ErrUsageSignIn
	}
	return antigravityCanonicalQuota(ctx, state.AccessToken)
}

// LiveCredentials: a live box gets agy's token file with its access alone, never the refresh token.
func (antigravityAgent) LiveCredentials() LiveCredentialSpec {
	return LiveCredentialSpec{
		Artifacts: []CredentialArtifact{{Name: antigravityTokenFile, Primary: true, Project: projectAntigravityToken}},
		AuthSignals: []string{"api key not valid", "unauthenticated", "please sign in", "authentication required",
			"modelprovider is set to"},
	}
}

// agy's stream-json, captured from scripted and live turns: a result event closes the run with the
// whole reply in result.response and its token totals in result.usage (input_tokens is fresh input;
// cache_read_tokens is cached input).
const antigravityConsultText = `antigravity_text() {
	jq -ers 'select(all(.[]; type=="object"))
		| select([.[] | select(.event=="result")]|length==1)
		| select(.[-1].event=="result" and .[-1].result.status=="SUCCESS")
		| .[-1].result.response | select(type=="string") | select(test("[^[:space:]]"))'
}
antigravity_delegate_text() {
	jq --unbuffered -jr '
		if .event=="step_update" and .step_update.step_type=="agent_response" and (.step_update.text_delta|type)=="string" then .step_update.text_delta
		elif .event=="result" and .result.status!="SUCCESS" and (.result.error|type)=="string" then .result.error, "\n"
		elif .event=="result" then "\n"
		else empty end'
}
antigravity_errors() {
	jq -r 'def text: strings | select(test("[^[:space:]]"));
		select(type=="object")
		| if .event=="result" and .result.status!="SUCCESS" then ((.result.error|text) // (.result.status|text) // "error")
		  else empty end'
}
`

const antigravityConsultUsage = `select([.[] | select(.event=="result")]|length==1)
		| select(.[-1].event=="result" and .[-1].result.status=="SUCCESS")
		| .[-1].result | select(type=="object")
		| {fresh:.usage.input_tokens, read:.usage.cache_read_tokens, output:.usage.output_tokens, duration:(if (.duration_seconds|type)=="number" then (.duration_seconds * 1000 | floor) else null end)}
		| select(.fresh|token) | select(.output|token)
		| .input = (.fresh + (if (.read|token) then .read else 0 end))
		| if (.read|token) then . else del(.read) end
		| if (.duration|token) then . else del(.duration) end`

// antigravityPromptLimitBytes is the largest consult prompt agy sends whole. agy 1.6.5 cuts a user turn
// at 192000 bytes, without an error, and the turn also holds about 4.3 KB agy adds after the prompt:
// the plan-mode instructions. A cut prompt loses its end, where the question is.
const antigravityPromptLimitBytes = 180 << 10

// antigravityConsultCommand adds the prompt. -p needs it as its value, so a long one goes over stdin as
// one stream-json message. agy's help names --input-format but not the message: this shape was found by
// probing agy 1.6.5.
func antigravityConsultCommand(command string) string {
	return consultPromptShell(command+` --output-format stream-json -p "$prompt"`, `peer_stdin=$attempt_dir/antigravity-message-$index
	jq -Rsc '{event:"user",message:{role:"user",content:.}}' <"$prompt_file" >"$peer_stdin" || return 1
	`+command+` --input-format stream-json --output-format stream-json`)
}

// ConsultFresh runs read-only (plan mode refuses commands and edits) and records the conversation agy
// chose, from its init event, only once the reply was usable.
func (antigravityAgent) ConsultFresh() string {
	return antigravityConsultCommand(`antigravity_run agy --mode plan ${model:+--model "$model"} ${effort:+--effort "$effort"}`) + `; finish_status=$?
	cid=$(jq -r 'select(.event=="init" and (.conversation_id|type)=="string") | .conversation_id | select(test("^[0-9a-fA-F-]{36}$"))' "$antigravity_raw" 2>/dev/null | head -n1)
	if [ "$finish_status" -eq 0 ] && [ -n "$cid" ]; then printf '%s' "$cid" >"$candidate_idfile"; fi
	return "$finish_status"`
}

func (antigravityAgent) ConsultResume() string {
	return antigravityConsultCommand(`antigravity_run agy --mode plan --conversation "$id" ${model:+--model "$model"} ${effort:+--effort "$effort"}`) + `; return "$?"`
}

func (antigravityAgent) DelegateExec() string {
	return `agy --dangerously-skip-permissions ${model:+--model "$model"} ${effort:+--effort "$effort"} --output-format stream-json -p "$prompt"`
}

func (antigravityAgent) UsagePrelude() string {
	return antigravityConsultText + consultPeerRowShell("antigravity", antigravityConsultUsage)
}

func (a antigravityAgent) ShellPrelude() string {
	return "# shellcheck disable=SC2034 # read by the wrapper through the peer's name\nantigravity_prompt_limit=" + strconv.Itoa(antigravityPromptLimitBytes) + "\n" +
		a.UsagePrelude() + consultCaptureShell("antigravity", "Antigravity")
}

// antigravityCanonicalQuota asks Code Assist for the account's limits the way agy does: loadCodeAssist
// names the account's project (a free account shares aicode-consumers), then retrieveUserQuotaSummary
// reports its buckets. Both are read-only; renewal stays on the host. Code Assist answers loadCodeAssist
// without the tier or project unless the client names itself as Antigravity (seen live, 2026-12-05), so
// the request carries coop's name around agy's product token.
func antigravityCanonicalQuota(ctx context.Context, access string) (UsageQuota, error) {
	header := http.Header{"Authorization": {"Bearer " + access}, "Content-Type": {"application/json"},
		"User-Agent": {"coop (antigravity/cli/" + antigravityVersion + ")"}}
	const endpoint = "https://" + antigravityCodeAssist + "/v1internal:"
	var info struct {
		Project string `json:"cloudaicompanionProject"`
		Current *struct {
			Name string `json:"name"`
		} `json:"currentTier"`
		Paid *struct {
			Name string `json:"name"`
		} `json:"paidTier"`
	}
	if err := readUsageQuota(ctx, http.MethodPost, endpoint+"loadCodeAssist", header, strings.NewReader(`{"metadata":{"ideType":"ANTIGRAVITY"}}`), &info); err != nil {
		return UsageQuota{}, err
	}
	if info.Project == "" {
		return UsageQuota{}, errors.New("the Antigravity account has no Code Assist project")
	}
	body, err := json.Marshal(map[string]string{"project": info.Project})
	if err != nil {
		return UsageQuota{}, err
	}
	var summary antigravityQuotaSummary
	if err := readUsageQuota(ctx, http.MethodPost, endpoint+"retrieveUserQuotaSummary", header, bytes.NewReader(body), &summary); err != nil {
		return UsageQuota{}, err
	}
	plan := ""
	if info.Current != nil {
		plan = info.Current.Name
	}
	if info.Paid != nil && info.Paid.Name != "" {
		plan = info.Paid.Name
	}
	return summary.quota(plan), nil
}

// antigravityQuotaSummary is Code Assist's RetrieveUserQuotaSummaryResponse: buckets, alone or in
// groups, each with the fraction left, an amount left, a window and the next reset. A free account's
// answer is one group, "Gemini Models", holding one weekly bucket.
type antigravityQuotaSummary struct {
	Buckets []antigravityQuotaBucket `json:"buckets"`
	Groups  []struct {
		Name    string                   `json:"displayName"`
		Buckets []antigravityQuotaBucket `json:"buckets"`
	} `json:"groups"`
}

type antigravityQuotaBucket struct {
	ID        string          `json:"bucketId"`
	Name      string          `json:"displayName"`
	Window    string          `json:"window"`
	Fraction  *float64        `json:"remainingFraction"`
	Amount    json.RawMessage `json:"remainingAmount"`
	Disabled  bool            `json:"disabled"`
	ResetTime string          `json:"resetTime"`
}

func (s antigravityQuotaSummary) quota(plan string) UsageQuota {
	out := UsageQuota{Plan: plan}
	seen := map[string]bool{}
	add := func(group string, bucket antigravityQuotaBucket) {
		if bucket.Disabled || bucket.ID != "" && seen[bucket.ID] {
			return
		}
		seen[bucket.ID] = true
		// The window ("weekly") names a bucket inside its group; its display name is a sentence
		// ("Weekly Limit Remaining").
		name := bucket.Window
		if name == "" {
			name = bucket.Name
		}
		if name == "" {
			name = bucket.ID
		}
		switch {
		case group != "" && name != "":
			name = group + " · " + name
		case group != "":
			name = group
		case name == "":
			name = "Antigravity"
		}
		entry := UsageBucket{Name: name, Reset: usageReset(bucket.ResetTime)}
		if bucket.Fraction != nil && *bucket.Fraction >= 0 && *bucket.Fraction <= 1 {
			used := (1 - *bucket.Fraction) * 100
			entry.Used = &used
		}
		// An int64 amount arrives as a JSON string; a number is taken as written.
		if amount := strings.Trim(string(bucket.Amount), `"`); amount != "" && amount != "null" && strings.Trim(amount, "0123456789") == "" {
			entry.Remaining = amount
		}
		out.Buckets = append(out.Buckets, entry)
	}
	for _, bucket := range s.Buckets {
		add("", bucket)
	}
	for _, group := range s.Groups {
		for _, bucket := range group.Buckets {
			add(group.Name, bucket)
		}
	}
	return out
}
