package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// credential is what the providers need from an account's credential file.
type credential struct {
	token        string
	organization string // Claude organization uuid
	account      string // ChatGPT account id
}

func loadCredential(ctx context.Context, h Host, a Auth) (credential, error) {
	raw, err := h.AuthJSON(ctx, a.AuthIndex)
	if err != nil {
		return credential{}, fmt.Errorf("read credential file: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return credential{}, fmt.Errorf("read credential file: %w", err)
	}
	cred := credential{
		token:        deepString(doc, "access_token"),
		organization: deepString(doc, "organization_uuid"),
		account:      deepString(doc, "account_id"),
	}
	if cred.token == "" {
		return credential{}, fmt.Errorf("the credential file has no access_token")
	}
	if cred.account == "" {
		cred.account = deepString(doc, "chatgpt_account_id")
	}
	if cred.account == "" {
		cred.account = accountFromIDToken(deepString(doc, "id_token"))
	}
	return cred, nil
}

// accountFromIDToken reads the ChatGPT account id out of a Codex id token.
func accountFromIDToken(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return deepString(claims, "chatgpt_account_id")
}

// deepString finds the first string stored under key anywhere in a JSON value.
func deepString(v any, key string) string {
	switch t := v.(type) {
	case map[string]any:
		if s, ok := t[key].(string); ok && s != "" {
			return s
		}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if s := deepString(t[k], key); s != "" {
				return s
			}
		}
	case []any:
		for _, child := range t {
			if s := deepString(child, key); s != "" {
				return s
			}
		}
	}
	return ""
}

// ErrThrottled is a read the provider refused with HTTP 429. Anthropic's usage
// endpoint allows only a few reads per account every few minutes.
var ErrThrottled = errors.New("upstream rate limited the request (HTTP 429)")

func checkStatus(resp HTTPResponse) error {
	switch {
	case resp.Status >= 200 && resp.Status < 300:
		return nil
	case resp.Status == 401 || resp.Status == 403:
		return fmt.Errorf("upstream rejected the account's token (HTTP %d)", resp.Status)
	case resp.Status == 429:
		return ErrThrottled
	}
	return fmt.Errorf("upstream returned HTTP %d: %s", resp.Status, snippet(resp.Body))
}

// firstString returns the first of the keys that holds a string in a JSON object.
func firstString(body []byte, keys ...string) string {
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return ""
	}
	for _, k := range keys {
		if s, ok := obj[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func snippet(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	if s == "" {
		return "(empty reply)"
	}
	return s
}

func parseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// sortCredits orders credits by expiry, soonest first, with open-ended ones last.
func sortCredits(credits []Credit) {
	sort.SliceStable(credits, func(i, j int) bool {
		a, b := credits[i].ExpiresAt, credits[j].ExpiresAt
		if a.IsZero() != b.IsZero() {
			return !a.IsZero()
		}
		if !a.Equal(b) {
			return a.Before(b)
		}
		return credits[i].ID < credits[j].ID
	})
}
