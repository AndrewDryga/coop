package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// agy's credential families, named as its own ACP server names them.
const (
	antigravityOAuth  = "oauth-personal"
	antigravityAPIKey = "gemini-api-key"
)

const (
	// antigravityTokenFile is where agy keeps a Google sign-in when there is no keyring, as in a box.
	antigravityTokenFile  = antigravityState + "/antigravity-oauth-token"
	antigravityTokenLimit = 1 << 20

	// Public installed-client identifiers from the pinned agy: the client ID its sign-in link names,
	// and the one secret of the three in the binary that Google pairs with it. Not account secrets;
	// renewal stays on the host. A new agy version is checked for the same pair.
	antigravityOAuthClientID     = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	antigravityOAuthClientSecret = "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"
	antigravityOAuthTokenURL     = "https://oauth2.googleapis.com/token"
)

func (antigravityAgent) NativeCredentials() NativeCredentialSpec {
	return NativeCredentialSpec{
		APIKeyFiles: func(key string) (map[string][]byte, error) { return map[string][]byte{"api-key": []byte(key)}, nil },
		Environment: nativeAPIEnvironment(antigravityAPIKey, "GEMINI_API_KEY"),
		Artifacts: []NativeCredentialArtifact{
			{Name: antigravityTokenFile, Limit: antigravityTokenLimit, RequiredAtSignIn: true, Import: importAntigravityToken, AccessOnly: projectAntigravityToken},
			{Name: "api-key", Limit: 4 << 10, Import: importNativeAPIKey, AccessOnly: importNativeAPIKey},
		},
		Inspect: inspectAntigravityNative, Renew: renewAntigravityNative, Complete: completeAntigravityNative,
		// agy posts Clearcut telemetry to play.googleapis.com on every headless run and has no switch
		// for it outside `agy acp`, so an open run's broker refuses the host.
		Broker: NativeBrokerSpec{Seed: seedAntigravityBroker, Routes: antigravityBrokerRoutes, Check: checkAntigravityBroker,
			RefusedHosts: []string{"play.googleapis.com"}},
	}
}

// antigravityGrant is the part of agy's token file Coop reads; every other field is kept as written.
type antigravityGrant struct {
	Access, Refresh, Kind string
	Expiry                time.Time
	Email                 string
}

func parseAntigravityToken(data []byte) (antigravityGrant, map[string]json.RawMessage, map[string]json.RawMessage, error) {
	var doc, token map[string]json.RawMessage
	if len(data) == 0 || len(data) > antigravityTokenLimit || json.Unmarshal(data, &doc) != nil || doc == nil ||
		json.Unmarshal(doc["token"], &token) != nil || token == nil {
		return antigravityGrant{}, nil, nil, errors.New("invalid Antigravity token file")
	}
	var grant antigravityGrant
	for _, field := range []struct {
		raw  json.RawMessage
		into *string
	}{{token["access_token"], &grant.Access}, {token["refresh_token"], &grant.Refresh}, {token["token_type"], &grant.Kind}, {doc["id_token_email"], &grant.Email}} {
		if len(field.raw) != 0 && json.Unmarshal(field.raw, field.into) != nil {
			return antigravityGrant{}, nil, nil, errors.New("invalid Antigravity token fields")
		}
	}
	if raw := token["expiry"]; len(raw) != 0 && json.Unmarshal(raw, &grant.Expiry) != nil {
		return antigravityGrant{}, nil, nil, errors.New("invalid Antigravity token expiry")
	}
	if grant.Kind != "" && !strings.EqualFold(grant.Kind, "Bearer") {
		return antigravityGrant{}, nil, nil, errors.New("unsupported Antigravity token type")
	}
	return grant, doc, token, nil
}

func importAntigravityToken(data []byte) ([]byte, error) {
	grant, doc, _, err := parseAntigravityToken(data)
	if err != nil {
		return nil, err
	}
	if !validNativeGrant(grant.Refresh) && !validNativeGrant(grant.Access) || !validNativeIdentity(grant.Email) {
		return nil, errors.New("the Antigravity sign-in holds no usable grant or account")
	}
	return nativeJSON(doc)
}

// projectAntigravityToken is the nonrenewable export for isolated live tests: the access alone.
func projectAntigravityToken(data []byte) ([]byte, error) {
	_, doc, token, err := parseAntigravityToken(data)
	if err != nil {
		return nil, err
	}
	delete(token, "refresh_token")
	doc["token"], err = json.Marshal(token)
	if err != nil {
		return nil, err
	}
	return nativeJSON(doc)
}

func inspectAntigravityNative(files map[string][]byte, now time.Time) (NativeCredentialState, error) {
	token, signedIn := files[antigravityTokenFile]
	key, hasKey := files["api-key"]
	switch {
	case signedIn && hasKey:
		return NativeCredentialState{}, errors.New("conflicting Antigravity authority")
	case hasKey:
		if len(key) == 0 || len(key) > 4<<10 || !validNativeGrant(string(key)) {
			return NativeCredentialState{}, errors.New("invalid Antigravity API key")
		}
		return NativeCredentialState{Selection: antigravityAPIKey, Principal: "opaque-api-key", AccessToken: string(key), Ready: true, APIKey: true}, nil
	case signedIn:
		grant, _, _, err := parseAntigravityToken(token)
		if err != nil {
			return NativeCredentialState{}, err
		}
		access, refreshable := validNativeGrant(grant.Access), validNativeGrant(grant.Refresh)
		if !access && !refreshable || !validNativeIdentity(grant.Email) || grant.Expiry.IsZero() && access {
			return NativeCredentialState{}, errors.New("invalid Antigravity sign-in")
		}
		return NativeCredentialState{Selection: antigravityOAuth, Principal: nativeTuple(grant.Email), AccountID: grant.Email,
			AccessToken: grant.Access, ExpiresAt: grant.Expiry, Refreshable: refreshable, Ready: refreshable || access && grant.Expiry.After(now)}, nil
	default:
		return NativeCredentialState{}, errors.New("no Antigravity sign-in or API key")
	}
}

// renewAntigravityNative renews a Google sign-in on the host whenever asked: the caller decides when
// renewal is due. It returns the files to publish, if any, even beside an error.
func renewAntigravityNative(ctx context.Context, files map[string][]byte, deadline time.Time, retain func([]byte) error) (map[string][]byte, error) {
	before, err := inspectAntigravityNative(files, time.Now())
	if err != nil {
		return nil, err
	}
	if before.Selection != antigravityOAuth || !before.Refreshable {
		return nil, errors.New("the Antigravity account needs host sign-in")
	}
	if !deadline.After(time.Now()) {
		return nil, errors.New("the Antigravity renewal deadline expired")
	}
	grant, _, _, err := parseAntigravityToken(files[antigravityTokenFile])
	if err != nil {
		return nil, err
	}
	values := url.Values{"client_id": {antigravityOAuthClientID}, "client_secret": {antigravityOAuthClientSecret},
		"grant_type": {"refresh_token"}, "refresh_token": {grant.Refresh}}
	raw, err := requestNativeRefresh(ctx, antigravityOAuthTokenURL, "application/x-www-form-urlencoded", []byte(values.Encode()), retain)
	if err != nil {
		return nil, err
	}
	next, err := completeAntigravityNative(files, raw, time.Now())
	if err != nil {
		return nil, err
	}
	after, err := inspectAntigravityNative(next, time.Now())
	if err != nil {
		return nil, err
	}
	if !after.ExpiresAt.After(deadline) {
		return next, errors.New("the Antigravity access renewed but does not cover the requested deadline")
	}
	return next, nil
}

// completeAntigravityNative applies a kept renewal answer, received at the given time, without
// contacting Google. The stored refresh token stays unless the answer carries a new one.
func completeAntigravityNative(files map[string][]byte, raw []byte, at time.Time) (map[string][]byte, error) {
	before, err := inspectAntigravityNative(files, at)
	if err != nil {
		return nil, err
	}
	_, doc, token, err := parseAntigravityToken(files[antigravityTokenFile])
	if err != nil {
		return nil, err
	}
	var returned map[string]json.RawMessage
	if json.Unmarshal(raw, &returned) != nil || returned == nil {
		return nil, errors.New("invalid Antigravity renewal answer")
	}
	var access string
	var expires json.Number
	if json.Unmarshal(returned["access_token"], &access) != nil || !validNativeGrant(access) || json.Unmarshal(returned["expires_in"], &expires) != nil {
		return nil, errors.New("the Antigravity renewal returned unusable access")
	}
	seconds, err := strconv.ParseInt(string(expires), 10, 64)
	if err != nil || seconds <= 0 || seconds > math.MaxInt32 {
		return nil, errors.New("the Antigravity renewal returned an invalid expiry")
	}
	for _, field := range []string{"refresh_token", "token_type"} {
		value, present := returned[field]
		if !present {
			continue
		}
		var text string
		if json.Unmarshal(value, &text) != nil || field == "refresh_token" && !validNativeGrant(text) ||
			field == "token_type" && !strings.EqualFold(text, "Bearer") {
			return nil, errors.New("the Antigravity renewal returned unsupported fields")
		}
		token[field] = bytes.Clone(value)
	}
	token["access_token"], _ = json.Marshal(access)
	token["expiry"], _ = json.Marshal(at.Add(time.Duration(seconds) * time.Second).UTC())
	token["expires_in"], _ = json.Marshal(seconds)
	if doc["token"], err = json.Marshal(token); err != nil {
		return nil, err
	}
	data, err := nativeJSON(doc)
	if err != nil {
		return nil, err
	}
	next := cloneNativeFiles(files)
	next[antigravityTokenFile] = data
	after, err := inspectAntigravityNative(next, at)
	if err != nil || after.Principal != before.Principal || after.Selection != before.Selection {
		return nil, errors.New("the Antigravity renewal changed the account; retained for recovery")
	}
	return next, nil
}

// antigravityBrokerMarker is the placeholder a box holds instead of a credential.
const antigravityBrokerMarker = "coop-native-antigravity-v1"

// antigravityFamilyEnv names the account's family to the box's agy launcher (antigravityFamilySetup).
const antigravityFamilyEnv = "COOP_NATIVE_ANTIGRAVITY_FAMILY"

// seedAntigravityBroker writes nothing into the account's home: both families share one home, and
// agy keeps its files a folder down, where Coop does not write. The family travels as an environment
// variable instead; agy's launcher selects the backend and lays down the placeholder token from it.
func seedAntigravityBroker(selection string) (NativeBrokerSeed, error) {
	out := publicNativeSeed(antigravityBrokerMarker)
	out.Family = selection
	switch selection {
	case antigravityAPIKey:
		out.Env["GEMINI_API_KEY"] = out.Marker
	case antigravityOAuth:
	default:
		return out, errors.New("unsupported Antigravity broker selection")
	}
	out.Env[antigravityFamilyEnv] = selection
	return out, nil
}

// antigravityPlaceholderToken is the token file a signed-in box holds: the placeholder as its access,
// no refresh token, and an expiry so far off that agy never tries to renew it. The broker swaps the
// placeholder for the account's access on the requests it declares.
const antigravityPlaceholderToken = `{"token":{"access_token":"` + antigravityBrokerMarker + `","token_type":"Bearer","refresh_token":"","expiry":"2100-01-01T00:00:00Z","expires_in":0},"auth_method":"consumer","id_token_email":"` + nativeBrokerEmail + `"}`

// antigravityFamilySetup is sourced by agy's launcher before every start. In a brokered box it points
// agy at the account's backend — settings.json's modelProvider, "gemini" for an API key and empty for
// the Google sign-in — and gives a signed-in box the placeholder token when it has none. It never
// fails a launch: agy reports a broken settings file itself.
const antigravityFamilySetup = "/etc/coop/antigravity-family.sh"

const antigravityFamilyScript = `case "${` + antigravityFamilyEnv + `:-}" in
` + antigravityAPIKey + `) coop_agy_provider=gemini ;;
` + antigravityOAuth + `) coop_agy_provider= ;;
*) coop_agy_provider=- ;;
esac
if [ "$coop_agy_provider" != - ]; then
	coop_agy_dir=$HOME/.gemini/` + antigravityState + `
	mkdir -p "$coop_agy_dir" 2>/dev/null || :
	coop_agy_token=$coop_agy_dir/antigravity-oauth-token
	if [ "$` + antigravityFamilyEnv + `" = ` + antigravityOAuth + ` ] && [ ! -e "$coop_agy_token" ] && [ ! -L "$coop_agy_token" ]; then
		(umask 077 && printf '%s\n' '` + antigravityPlaceholderToken + `' >"$coop_agy_token") 2>/dev/null || :
	fi
	coop_agy_settings=$coop_agy_dir/settings.json
	coop_agy_tmp=$coop_agy_settings.coop-$$
	if [ -s "$coop_agy_settings" ]; then
		if jq --arg p "$coop_agy_provider" '.modelProvider = $p' "$coop_agy_settings" >"$coop_agy_tmp" 2>/dev/null && mv -f "$coop_agy_tmp" "$coop_agy_settings" 2>/dev/null; then :; fi
	elif printf '{"modelProvider":"%s"}\n' "$coop_agy_provider" >"$coop_agy_tmp" 2>/dev/null && mv -f "$coop_agy_tmp" "$coop_agy_settings" 2>/dev/null; then :
	fi
	rm -f "$coop_agy_tmp"
	unset coop_agy_dir coop_agy_token coop_agy_settings coop_agy_tmp
fi
unset coop_agy_provider
`

// checkAntigravityBroker refuses a box home whose token file holds anything but the placeholder.
func checkAntigravityBroker(files map[string][]byte, seed NativeBrokerSeed) error {
	if _, exists := files["api-key"]; exists {
		return errNativeBrokerDiverged
	}
	data, exists := files[antigravityTokenFile]
	if !exists {
		return nil
	}
	grant, _, _, err := parseAntigravityToken(data)
	if err != nil || grant.Access != seed.Marker || grant.Refresh != "" {
		return errNativeBrokerDiverged
	}
	return nil
}

// antigravityCodeAssist is the Google service agy calls with a signed-in account's access.
const antigravityCodeAssist = "daily-cloudcode-pa.googleapis.com"

// antigravityBrokerRoutes are the requests agy 1.5.24 sends with the account's credential, captured
// through a logging broker (qualification task 2026-12-04, artifacts/report.md). recordTrajectoryAnalytics,
// which reports a conversation's analytics, is left out on purpose: the broker refuses it, and agy
// finishes its turn without it.
func antigravityBrokerRoutes(selection string) ([]NativeBrokerRoute, error) {
	switch selection {
	case antigravityAPIKey:
		// search_web asks a small model to answer with Google Search grounding in one
		// generateContent call; every turn of the conversation streams.
		return []NativeBrokerRoute{{Host: "generativelanguage.googleapis.com", Method: "POST", Path: "/v1beta/models/", Segment: "token",
			Suffix: ":streamGenerateContent", Query: "alt=sse", Header: "X-Goog-Api-Key"},
			{Host: "generativelanguage.googleapis.com", Method: "POST", Path: "/v1beta/models/", Segment: "token",
				Suffix: ":generateContent", Header: "X-Goog-Api-Key", WebSearch: true}}, nil
	case antigravityOAuth:
		var out []NativeBrokerRoute
		for _, operation := range antigravityCodeAssistOperations {
			out = append(out, NativeBrokerRoute{Host: antigravityCodeAssist, Method: "POST", Path: "/v1internal:" + operation, Header: "Authorization", HeaderPrefix: "Bearer "})
		}
		out = append(out, NativeBrokerRoute{Host: antigravityCodeAssist, Method: "POST", Path: "/v1internal:streamGenerateContent", Query: "alt=sse", Header: "Authorization", HeaderPrefix: "Bearer "},
			NativeBrokerRoute{Host: antigravityCodeAssist, Method: "POST", Path: "/v1internal:generateContent", Header: "Authorization", HeaderPrefix: "Bearer ", WebSearch: true},
			NativeBrokerRoute{Host: "www.googleapis.com", Method: "GET", Path: "/oauth2/v2/userinfo", Header: "Authorization", HeaderPrefix: "Bearer "})
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported Antigravity broker selection")
	}
}

var antigravityCodeAssistOperations = []string{"loadCodeAssist", "onboardUser", "retrieveUserQuotaSummary", "fetchAdminControls",
	"fetchAvailableModels", "fetchUserInfo", "listExperiments", "writeTrajectoryAcls"}
