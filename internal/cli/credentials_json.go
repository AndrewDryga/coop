package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
)

// credentialsJSON is coop credentials --json: every account Coop can use, by agent.
type credentialsJSON struct {
	Version int                  `json:"version"`
	Agents  []credentialsAgentJS `json:"agents"`
}

type credentialsAgentJS struct {
	Agent    string                 `json:"agent"`
	Accounts []credentialsAccountJS `json:"accounts"`
	// MissingDefault is the marked default when no account of that name exists.
	MissingDefault string `json:"missing_default,omitempty"`
	// ListingError is why the accounts could not all be listed, so some may be missing.
	ListingError string `json:"listing_error,omitempty"`
}

type credentialsAccountJS struct {
	Account string `json:"account"`
	Default bool   `json:"default"`
	// SignIn is ok, not_signed_in or sign_in_again (a saved sign-in that can no longer work).
	SignIn string `json:"sign_in"`
	// Login is the command that fixes a sign-in that is not ok.
	Login string `json:"login,omitempty"`
	// Source is stored (a sign-in Coop saved) or environment (a key in the environment file).
	Source      string     `json:"source"`
	RefreshedAt *time.Time `json:"refreshed_at,omitempty"` // when its token material last changed
	// Server is how a target names the inference server this account holds, such as openrouter.
	Server string `json:"server,omitempty"`
}

func signInWord(s agents.SignIn) string {
	switch s {
	case agents.NotSignedIn:
		return "not_signed_in"
	case agents.SignInAgain:
		return "sign_in_again"
	}
	return "ok"
}

func printCredentialsJSON(blocks []accountBlock) error {
	body, err := json.MarshalIndent(credentialsDocument(blocks), "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return err
}

func credentialsDocument(blocks []accountBlock) credentialsJSON {
	doc := credentialsJSON{Version: 1, Agents: []credentialsAgentJS{}}
	for _, block := range blocks {
		entry := credentialsAgentJS{Agent: block.agent, Accounts: []credentialsAccountJS{}, MissingDefault: block.missingDefault}
		if block.unlisted != nil {
			entry.ListingError = block.unlisted.Error()
		}
		for _, row := range block.rows {
			account := credentialsAccountJS{Account: row.profile, Default: row.isDefault, SignIn: signInWord(row.signIn), Source: "stored", Server: row.server}
			if row.signIn != agents.SignedIn {
				account.Login = row.remedy
			}
			if row.env {
				account.Source = "environment"
			}
			if !row.refreshed.IsZero() {
				at := row.refreshed.UTC()
				account.RefreshedAt = &at
			}
			entry.Accounts = append(entry.Accounts, account)
		}
		doc.Agents = append(doc.Agents, entry)
	}
	return doc
}
