package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
)

// accountServerCredit reads what an OpenRouter account has left, for `coop usage`. ok is false for
// every other account, which keeps its provider's own lookup. The read is made from this computer
// with the account's saved key, as the sign-in's model list is: the key goes only to the account's
// fixed endpoint, and never to a box, a log or an argument.
func accountServerCredit(ctx context.Context, cfg *config.Config, ag agents.Agent, account string) (quota agents.UsageQuota, ok bool, err error) {
	if ag.NativeCredentials().Inspect == nil {
		return quota, false, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	record, exists, err := readActiveNativeAccount(readCtx, cfg.NativeAuthorityConfig(), ag, account)
	if err != nil || !exists || record == nil || record.Revoked {
		return quota, false, nil
	}
	state, err := ag.NativeCredentials().Inspect(record.Artifacts, time.Now())
	if err != nil || state.Backend == nil || state.Backend.Kind != agents.CodexOpenRouter || state.Backend.Keyless || state.AccessToken == "" {
		return quota, false, nil
	}
	quota, err = openRouterCredit(ctx, state.Backend.Endpoint, state.AccessToken)
	quota.Auth = "OpenRouter"
	return quota, true, err
}

// openRouterCredit asks OpenRouter for the account's credit and for the key's own limit. The
// account's credit needs a key its owner made; another key is refused there and still reports its
// own limit. It follows no redirect, so the key reaches only endpoint.
func openRouterCredit(ctx context.Context, endpoint, key string) (agents.UsageQuota, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var quota agents.UsageQuota
	var credits struct {
		Data struct {
			Total *float64 `json:"total_credits"`
			Used  *float64 `json:"total_usage"`
		} `json:"data"`
	}
	creditErr := openRouterGet(ctx, endpoint+"/credits", key, &credits)
	if creditErr == nil && credits.Data.Total != nil && credits.Data.Used != nil && amounts(*credits.Data.Total, *credits.Data.Used) {
		total, used := *credits.Data.Total, *credits.Data.Used
		bucket := agents.UsageBucket{Name: "Credit", Remaining: usd(total-used) + " left of " + usd(total)}
		if total > 0 {
			percent := min(max(used/total*100, 0), 100)
			bucket.Used = &percent
		}
		quota.Buckets = append(quota.Buckets, bucket)
	}
	var own struct {
		Data struct {
			Limit     *float64 `json:"limit"`
			Remaining *float64 `json:"limit_remaining"`
			Reset     *string  `json:"limit_reset"`
		} `json:"data"`
	}
	keyErr := openRouterGet(ctx, endpoint+"/key", key, &own)
	if keyErr == nil && own.Data.Limit != nil && own.Data.Remaining != nil && amounts(*own.Data.Limit) && math.Abs(*own.Data.Remaining) <= maxAmount {
		limit, left := *own.Data.Limit, *own.Data.Remaining
		name := "Key limit"
		// Only the words OpenRouter documents: the name is shown as it is.
		if own.Data.Reset != nil && slices.Contains([]string{"daily", "weekly", "monthly"}, *own.Data.Reset) {
			name = "Key limit, " + *own.Data.Reset
		}
		bucket := agents.UsageBucket{Name: name, Remaining: usd(left) + " left of " + usd(limit)}
		if limit > 0 {
			percent := min(max((limit-left)/limit*100, 0), 100)
			bucket.Used = &percent
		}
		quota.Buckets = append(quota.Buckets, bucket)
	}
	if len(quota.Buckets) == 0 && keyErr != nil {
		return quota, keyErr
	}
	return quota, nil
}

// maxAmount bounds a figure worth showing: a larger one is a mistake, and would print as hundreds
// of digits.
const maxAmount = 1e12

// amounts reports whether each figure is one a balance can be: not negative, and not absurd.
func amounts(values ...float64) bool {
	for _, value := range values {
		if !(value >= 0 && value <= maxAmount) {
			return false
		}
	}
	return true
}

func usd(amount float64) string {
	if amount < 0 {
		return fmt.Sprintf("-$%.2f", -amount)
	}
	return fmt.Sprintf("$%.2f", amount)
}

// openRouterGet reads one JSON answer. Its errors are co:op's own words: an answer's body may
// repeat what was sent.
func openRouterGet(ctx context.Context, url, key string, into any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return errors.New("the address is not valid")
	}
	request.Header.Set("Authorization", "Bearer "+key)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return errors.New("OpenRouter could not be reached")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		// The key expired, or was removed or replaced at OpenRouter: the account has to be signed in
		// again.
		if openRouterKeyExpired(response) {
			return agents.UsageRefusal("OpenRouter says this API key expired")
		}
		return agents.UsageRefusal("OpenRouter refused this API key (401)")
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("OpenRouter answered %d", response.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(into); err != nil {
		return errors.New("OpenRouter's answer could not be read")
	}
	return nil
}

// openRouterKeyExpired reports whether a 401 says the key reached its expiry date. The answer is
// only compared with the known wording, in its error message or its WWW-Authenticate header.
func openRouterKeyExpired(response *http.Response) bool {
	expired := func(said string) bool {
		return strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(said), "."), "API key expired")
	}
	for _, challenge := range response.Header.Values("WWW-Authenticate") {
		if _, description, ok := strings.Cut(challenge, `error_description="`); ok {
			if description, _, ok = strings.Cut(description, `"`); ok && expired(description) {
				return true
			}
		}
	}
	var answer struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	return json.NewDecoder(io.LimitReader(response.Body, 4<<10)).Decode(&answer) == nil && expired(answer.Error.Message)
}
