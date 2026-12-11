package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
)

// usageJSON is coop usage --json: each account's limits as its provider reports them and what its
// recorded requests cost over the last 30 days.
type usageJSON struct {
	Version  int                `json:"version"`
	Accounts []usageAccountJSON `json:"accounts"`
	// Unlisted names an agent whose accounts or history could not all be listed, with the reason.
	Unlisted map[string]string `json:"unlisted,omitempty"`
}

type usageAccountJSON struct {
	Agent   string `json:"agent"`
	Account string `json:"account,omitempty"` // empty for history no single account owns
	// Shared is history this computer has that no single account owns.
	Shared bool   `json:"shared,omitempty"`
	Plan   string `json:"plan,omitempty"`
	// Auth names a sign-in kind with no provider limits, such as "API key".
	Auth   string           `json:"auth,omitempty"`
	Note   string           `json:"note,omitempty"`
	Limits []usageLimitJSON `json:"limits"`
	// ResetCredits is how many limit resets the account can still use, when its provider has them.
	ResetCredits *usageResetsJSON `json:"reset_credits,omitempty"`
	// LimitsError is why the provider's limits could not be read.
	LimitsError string `json:"limits_error,omitempty"`
	// Login is the command that fixes a sign-in that kept the limits from being read, as in
	// coop credentials --json.
	Login string         `json:"login,omitempty"`
	Spend usageSpendJSON `json:"spend_30_days"`
}

type usageLimitJSON struct {
	Name        string     `json:"name"`
	UsedPercent *float64   `json:"used_percent,omitempty"` // absent when the provider does not say
	Remaining   string     `json:"remaining,omitempty"`    // as the provider words it
	ResetsAt    *time.Time `json:"resets_at,omitempty"`
	Available   *bool      `json:"available,omitempty"`
	Note        string     `json:"note,omitempty"`
}

type usageResetsJSON struct {
	Available   *int64      `json:"available,omitempty"`
	Expirations []time.Time `json:"expirations,omitempty"`
}

// usageSpendJSON is what the recorded requests would cost at list prices. Available is false when
// this computer has no history for the account.
type usageSpendJSON struct {
	USD         float64 `json:"usd"`
	Available   bool    `json:"available"`
	Partial     bool    `json:"partial,omitempty"`
	Approximate bool    `json:"approximate,omitempty"`
	Unpriced    int     `json:"unpriced_requests,omitempty"`
}

// usageLimitsError splits a failed limits lookup into its reason and, when a sign-in would fix it,
// the login command, so a program does not parse the remedy out of the prose.
func usageLimitsError(err error) (reason, login string) {
	if err == nil {
		return "", ""
	}
	var signIn *agents.SignInError
	if !errors.As(err, &signIn) {
		return err.Error(), ""
	}
	reason = signIn.Need.Label()
	if signIn.Err != nil {
		reason += ": " + signIn.Err.Error()
	}
	return reason, agents.LoginCommand(signIn.Target)
}

func printUsageJSON(rows []usageCredential, unlisted usageUnlisted) error {
	doc := usageJSON{Version: 1, Accounts: []usageAccountJSON{}}
	for _, row := range rows {
		account := usageAccountJSON{
			Agent: row.provider, Account: row.account, Shared: row.shared,
			Plan: row.quota.Plan, Auth: row.quota.Auth, Note: row.quota.Note, Limits: []usageLimitJSON{},
			Spend: usageSpendJSON{USD: row.value.USD, Available: row.value.Available, Partial: row.value.Partial, Approximate: row.value.Approximate, Unpriced: row.value.Unpriced + row.unpricedTurns},
		}
		for _, bucket := range row.quota.Buckets {
			limit := usageLimitJSON{Name: bucket.Name, UsedPercent: bucket.Used, Remaining: bucket.Remaining, Available: bucket.Available, Note: bucket.Note}
			if !bucket.Reset.IsZero() {
				at := bucket.Reset.UTC()
				limit.ResetsAt = &at
			}
			account.Limits = append(account.Limits, limit)
		}
		if resets := row.quota.Resets; resets != nil {
			account.ResetCredits = &usageResetsJSON{Available: resets.Available, Expirations: resets.Expirations}
		}
		account.LimitsError, account.Login = usageLimitsError(row.quotaErr)
		doc.Accounts = append(doc.Accounts, account)
	}
	for _, failures := range []map[string]error{unlisted.history, unlisted.accounts} {
		for name, err := range failures {
			if doc.Unlisted == nil {
				doc.Unlisted = map[string]string{}
			}
			doc.Unlisted[name] = err.Error()
		}
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return err
}
