package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// NativeCredentialArtifact is a bounded native input to the host-only account
// authority. Import retains renewal grants but strips settings and history.
type NativeCredentialArtifact struct {
	Name             string
	Limit            int64
	Required         bool
	RequiredAtSignIn bool // written by the native login, but optional in a transferred account
	Import           func([]byte) ([]byte, error)
	AccessOnly       func([]byte) ([]byte, error) // explicit nonrenewable export for isolated live tests
}

// NativeCredentialState separates stable account identity from usability of a
// particular access grant. Short issued rotations still need durable custody.
type NativeCredentialState struct {
	Selection   string
	Principal   string
	AccessToken string
	AccountID   string
	ExpiresAt   time.Time
	Refreshable bool
	Ready       bool
	APIKey      bool
	// Backend is set for an account a person bound on the host to an inference server that is not
	// the provider's own. Its key, when it has one, is AccessToken.
	Backend *NativeBackend
}

// NativeBackend is the inference server one account is bound to. Only the host account record
// supplies it: no project, environment or box input selects the endpoint, the key or the models.
type NativeBackend struct {
	Kind     string            // the account's selection, such as "openrouter" or "selfhosted"
	Endpoint string            // canonical base URL, ending in /v1
	Host     string            // the endpoint's domain; empty for the host's own loopback server
	Loopback bool              // the server listens on this computer's loopback address
	Keyless  bool              // the server takes no credential
	Models   map[string]string // alias a target can spell -> the server's exact model ID
	Windows  map[string]int64  // exact model ID -> context window in tokens, where known
}

// NativeBackendPlan is what one run of a backend account needs beyond its selection's seed.
type NativeBackendPlan struct {
	Routes []NativeBrokerRoute
	Files  []SystemFile // public settings, read-only in the box
}

type NativeCredentialSpec struct {
	ControllerImport func(NativeCredentialState, map[string][]byte) error // supported authority for a controller-managed account
	APIKeyFiles      func(string) (map[string][]byte, error)              // canonical storage for a key selected in the Coop environment file
	Environment      func(selection, key, value string) (NativeCredentialState, error)
	Artifacts        []NativeCredentialArtifact
	Select           func(map[string][]byte) (map[string][]byte, error)
	Inspect          func(map[string][]byte, time.Time) (NativeCredentialState, error)
	Renew            func(context.Context, map[string][]byte, time.Time, func([]byte) error) (map[string][]byte, error)
	// Complete is Renew's second half: it turns the provider's 200 answer, received at the given
	// time, into the next credential files without contacting the provider. Coop runs it again on
	// the answer it kept when a renewal was interrupted before the grant was published.
	Complete func(files map[string][]byte, received []byte, at time.Time) (map[string][]byte, error)
	Broker   NativeBrokerSpec
}

func nativeAPIEnvironment(family, envKey string) func(string, string, string) (NativeCredentialState, error) {
	return func(selection, key, value string) (NativeCredentialState, error) {
		if selection != "" && selection != family || key != envKey || !validNativeGrant(value) {
			return NativeCredentialState{}, errors.New("unsupported native API-key selection")
		}
		return NativeCredentialState{Selection: family, Principal: "opaque-api-key", AccessToken: value, Ready: true, APIKey: true}, nil
	}
}

// Seed accepts only the selected family, never credential bytes. These public
// selectors are not capabilities: the broker's private run namespace admits.
type NativeBrokerSpec struct {
	BindStorageIdentity bool
	MergeJSON           []string // public settings artifacts that may already contain native defaults
	Env                 func(selection, effort string) (map[string]string, error)
	CheckFiles          []NativeCredentialArtifact
	Seed                func(string) (NativeBrokerSeed, error)
	Routes              func(string) ([]NativeBrokerRoute, error)
	// Backend plans a run of an account bound to another inference server. Routes refuses such a
	// selection, so a caller that never learned of backends serves nothing for one.
	Backend func(NativeBackend) (NativeBackendPlan, error)
	Check   func(map[string][]byte, NativeBrokerSeed) error
	// RefusedHosts are hosts an open run's broker refuses outright when the client asks its proxy
	// for them, such as a telemetry intake the client has no switch for. A filtered run's policy
	// already allows them no rule.
	RefusedHosts []string
}
type NativeBrokerSeed struct {
	StorageHostname, StorageUsername string
	Family                           string // bounded, non-secret network family label
	Files                            map[string][]byte
	Env                              map[string]string
	Helper                           []byte
	Marker                           string
}
type NativeBrokerRoute struct {
	CredentialFree            bool
	RejectCredentials         bool
	Host, Method, Path, Query string
	Segment, Suffix           string
	Queries                   []NativeBrokerQuery
	Header, HeaderPrefix      string
	AccountHeader             string
	MaxResponseBytes          int64
	SetsPointer, UsesPointer  string
	// Models, when set, are the only values the request body's top-level "model" may have: each
	// alias, which the trusted hop replaces with its exact model ID, and each exact ID itself.
	Models map[string]string
	// Alias the selected identity in account discovery without changing routing.
	AccountResponse *NativeBrokerAccountResponse
	// WebSearch marks a route only the client's web search uses. An eval trial, which must not
	// search the web, runs without it.
	WebSearch bool
}

// Literal object keys for one bounded selected-identity projection, not JSON paths.
type NativeBrokerAccountResponse struct {
	Header, CollectionKey, IDKey, LegacyObjectKey, LegacyIDKey, OrderingKey, DefaultIDKey string
}
type NativeBrokerQuery struct {
	Name     string
	Values   []string
	Optional bool
	MaxBytes int
	// Admitted from the client but never sent upstream, so the provider answers without it.
	Dropped bool
}

const NativeBrokerAccount = "coop-broker-account"
const nativeBrokerUser = "coop-broker-user"
const nativeBrokerEmail = "account-selected-in-coop@broker.invalid"
const nativeBrokerExpiry int64 = 4102444800

func publicNativeSeed(marker string) NativeBrokerSeed {
	return NativeBrokerSeed{Files: map[string][]byte{}, Env: map[string]string{}, Marker: marker}
}

var errNativeBrokerDiverged = errors.New("native credentials changed or were removed; preserved for recovery - use host sign-in and explicitly recover this native home before retrying")

func nativePublicObject(data []byte) (map[string]json.RawMessage, error) {
	var doc map[string]json.RawMessage
	if len(data) == 0 || len(data) > 1<<20 || json.Unmarshal(data, &doc) != nil || doc == nil {
		return nil, errNativeBrokerDiverged
	}
	return doc, nil
}
func nativePublicString(doc map[string]json.RawMessage, key string) (string, error) {
	raw, ok := doc[key]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", nil
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", errNativeBrokerDiverged
	}
	return value, nil
}
func brokerJWT(claims any) (string, error) {
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	return "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0." + base64.RawURLEncoding.EncodeToString(raw) + ".Y29vcC1icm9rZXI", nil
}

func nativeJSON(value any) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil || len(data) >= 1<<20 {
		return nil, errors.New("native credential serialization failed")
	}
	return append(data, '\n'), nil
}

func cloneNativeFiles(files map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(files))
	for name, data := range files {
		out[name] = bytes.Clone(data)
	}
	return out
}

func nativeTuple(parts ...string) string {
	data, _ := json.Marshal(parts)
	return string(data)
}

func validNativeGrant(value string) bool {
	return value != "" && len(value) <= 32<<10 && !strings.ContainsAny(value, "\x00\r\n")
}

func validNativeIdentity(value string) bool {
	return value != "" && len(value) <= 4096 && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\x00\r\n")
}

func validNativeIssuedStrings(data []byte, names ...string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return false
	}
	for _, name := range names {
		if raw, exists := fields[name]; exists {
			var value string
			if json.Unmarshal(raw, &value) != nil || !validNativeGrant(value) {
				return false
			}
		}
	}
	return true
}

type nativeJWTClaims struct {
	Subject string `json:"sub"`
	Email   string `json:"email"`
	Expiry  int64  `json:"exp"`
	Auth    struct {
		AccountID string `json:"chatgpt_account_id"`
		UserID    string `json:"chatgpt_user_id"`
	} `json:"https://api.openai.com/auth"`
}

func nativeJWT(token string) (nativeJWTClaims, error) {
	var claims nativeJWTClaims
	if !validNativeGrant(token) {
		return claims, errors.New("invalid native token")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims, errors.New("invalid native token shape")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(raw) > 16<<10 || json.Unmarshal(raw, &claims) != nil {
		return claims, errors.New("invalid native token claims")
	}
	return claims, nil
}

var nativeRefreshClient = &http.Client{Timeout: 20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// ErrRenewalRefused is the provider refusing the saved grant itself (OAuth invalid_grant, or Codex's
// refresh_token_expired, _reused or _invalidated): only a fresh sign-in helps.
var ErrRenewalRefused = errors.New("the provider no longer accepts this account's saved sign-in; run coop login")

// ErrRenewalUnavailable is a renewal the provider did not answer, answered with a server error or a
// rate limit, or whose answer was cut off: nothing usable came back, so a later renewal may ask again.
// When part of a cut-off 200 answer arrived, that part was kept, and the kept answer decides instead:
// the renewal completes from it, or, when it cannot be used, the account refuses until a host sign-in
// (errAccountRenewalUncertain in package box), which also ends a running box's access.
var ErrRenewalUnavailable = errors.New("native renewal request failed")

// renewalRefusal is ErrRenewalRefused for a 400 or 401 answer that names a refused grant: in the
// OAuth "error" string, a nested "error.code" (OpenAI) or "error.type" (Claude), or a top-level
// "code". Any other answer is nil: it refused this request, not the grant.
func renewalRefusal(status int, raw []byte) error {
	var answer struct {
		Error json.RawMessage `json:"error"`
		Code  string          `json:"code"`
	}
	if status != http.StatusBadRequest && status != http.StatusUnauthorized || json.Unmarshal(raw, &answer) != nil {
		return nil
	}
	codes := []string{answer.Code}
	var code string
	if json.Unmarshal(answer.Error, &code) == nil {
		codes = append(codes, code)
	}
	var nested struct {
		Code string `json:"code"`
		Type string `json:"type"`
	}
	if json.Unmarshal(answer.Error, &nested) == nil {
		codes = append(codes, nested.Code, nested.Type)
	}
	for _, code := range codes {
		switch code {
		case "invalid_grant", "refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated":
			return ErrRenewalRefused
		}
	}
	return nil
}

// requestNativeRefresh sends one refresh grant; the caller wrote its renewal intent first. A 200
// answer may hold the account's only new grant, so retain keeps it before anything parses it, and a
// failed retain still returns it: publishing the grant keeps it too. Any other answer issued nothing
// and is never kept. The exchange outlives the caller's cancellation, bounded by its own timeout:
// abandoning a request the provider may already be answering would strand the grant it issues.
func requestNativeRefresh(ctx context.Context, endpoint, contentType string, body []byte, retain func([]byte) error) ([]byte, error) {
	if retain == nil {
		return nil, errors.New("native renewal requires durable response custody")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid native renewal request")
	}
	request.Header.Set("Content-Type", contentType)
	response, err := nativeRefreshClient.Do(request)
	if err != nil {
		return nil, ErrRenewalUnavailable
	}
	defer response.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if response.StatusCode != http.StatusOK {
		if refusal := renewalRefusal(response.StatusCode, raw); refusal != nil {
			return nil, refusal
		}
		if response.StatusCode >= 500 || response.StatusCode == http.StatusTooManyRequests {
			return nil, fmt.Errorf("%w (HTTP %d)", ErrRenewalUnavailable, response.StatusCode)
		}
		return nil, fmt.Errorf("native renewal refused (HTTP %d)", response.StatusCode)
	}
	if len(raw) != 0 {
		_ = retain(bytes.Clone(raw[:min(len(raw), 1<<20)]))
	}
	if readErr != nil || len(raw) == 0 || len(raw) > 1<<20 {
		// Whatever part of the answer arrived was kept; that kept answer, not this error, decides
		// whether the account can be renewed again.
		return nil, fmt.Errorf("%w: response incomplete", ErrRenewalUnavailable)
	}
	return raw, nil
}

func importNativeAPIKey(data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) > 4<<10 || !validNativeGrant(string(data)) {
		return nil, errors.New("invalid API key")
	}
	return bytes.Clone(data), nil
}

func controllerToken(s string) bool {
	return len(s) >= 8 && len(s) <= 8192 && utf8.ValidString(s) && !strings.ContainsAny(s, "\r\n\x00")
}
