package gearbox

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
)

// CredentialType is the required `type` parameter of a supplied credential.
type CredentialType string

// The credential types the contract defines.
const (
	CredentialAPIKey           CredentialType = "api-key"
	CredentialBedrockShortTerm CredentialType = "bedrock-short-term"
	CredentialFederated        CredentialType = "federated"
)

// Credential is one provider credential. Its value is unexported so every
// formatting path is redacted; read it only through the header serialiser.
type Credential struct {
	typ   CredentialType
	value string
}

// APIKey is an API key credential.
func APIKey(value string) Credential {
	return Credential{typ: CredentialAPIKey, value: value}
}

// BedrockShortTermKey is a Bedrock short-term API key credential.
func BedrockShortTermKey(value string) Credential {
	return Credential{typ: CredentialBedrockShortTerm, value: value}
}

// FederatedToken is a token the application minted from its own identity.
func FederatedToken(value string) Credential {
	return Credential{typ: CredentialFederated, value: value}
}

// NewCredential builds a credential of an arbitrary type. The server refuses a
// type it does not know; this stays forward-compatible with a new one.
func NewCredential(t CredentialType, value string) (Credential, error) {
	if t == "" {
		return Credential{}, fmt.Errorf("gearbox: credential type is empty")
	}
	if value == "" {
		return Credential{}, fmt.Errorf("gearbox: credential value is empty")
	}
	return Credential{typ: t, value: value}, nil
}

// Type reports the credential's `type` parameter.
func (c Credential) Type() CredentialType { return c.typ }

// String renders the credential redacted.
func (c Credential) String() string {
	if c.typ == "" {
		return "[REDACTED]"
	}
	return string(c.typ) + ":[REDACTED]"
}

// GoString renders the credential redacted.
func (c Credential) GoString() string { return c.String() }

// Format renders the credential redacted for every verb.
func (c Credential) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, c.String()) }

// MarshalJSON renders the credential redacted: it is never serialised.
func (c Credential) MarshalJSON() ([]byte, error) { return json.Marshal(c.String()) }

// MarshalText renders the credential redacted.
func (c Credential) MarshalText() ([]byte, error) { return []byte(c.String()), nil }

// LogValue renders the credential redacted.
func (c Credential) LogValue() slog.Value { return slog.StringValue(c.String()) }

// Credentials is the set sent in the `Gearbox-Credentials` header, keyed by
// provider name.
type Credentials map[string]Credential

// String renders the set redacted.
func (c Credentials) String() string {
	if len(c) == 0 {
		return "Gearbox-Credentials{}"
	}
	providers := make([]string, 0, len(c))
	for provider := range c {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	var b strings.Builder
	b.WriteString("Gearbox-Credentials{")
	for i, provider := range providers {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(provider)
		b.WriteString(":")
		b.WriteString(c[provider].String())
	}
	b.WriteString("}")
	return b.String()
}

// GoString renders the set redacted.
func (c Credentials) GoString() string { return c.String() }

// Format renders the set redacted for every verb.
func (c Credentials) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, c.String()) }

// MarshalJSON renders the set redacted: it is never serialised.
func (c Credentials) MarshalJSON() ([]byte, error) { return json.Marshal(c.String()) }

// MarshalText renders the set redacted.
func (c Credentials) MarshalText() ([]byte, error) { return []byte(c.String()), nil }

// LogValue renders the set redacted.
func (c Credentials) LogValue() slog.Value { return slog.StringValue(c.String()) }

// header serialises the set as the RFC 9651 dictionary DESIGN §12.1 defines:
// provider keys, sf-string values, and a required `type` sf-string parameter.
// A value the grammar cannot carry is an error, never a mangled header.
func (c Credentials) header() (string, error) {
	if len(c) == 0 {
		return "", nil
	}
	providers := make([]string, 0, len(c))
	for provider := range c {
		providers = append(providers, provider)
	}
	sort.Strings(providers)

	var b strings.Builder
	for i, provider := range providers {
		if err := validateKey(provider); err != nil {
			return "", fmt.Errorf("gearbox: provider %q: %w", provider, err)
		}
		cred := c[provider]
		if cred.value == "" {
			return "", fmt.Errorf("gearbox: provider %q: empty credential", provider)
		}
		if cred.typ == "" {
			return "", fmt.Errorf("gearbox: provider %q: empty credential type", provider)
		}
		if err := validateSFString(cred.value); err != nil {
			return "", fmt.Errorf("gearbox: provider %q: %w", provider, err)
		}
		if err := validateSFString(string(cred.typ)); err != nil {
			return "", fmt.Errorf("gearbox: provider %q type: %w", provider, err)
		}
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(provider)
		b.WriteByte('=')
		writeSFString(&b, cred.value)
		b.WriteString(";type=")
		writeSFString(&b, string(cred.typ))
	}
	return b.String(), nil
}

// validateKey enforces RFC 9651's dictionary key grammar. The contract's
// provider names are lowercase; an uppercase or spaced key is a caller bug.
func validateKey(key string) error {
	if key == "" {
		return fmt.Errorf("empty key")
	}
	for i, r := range key {
		if i == 0 {
			if (r < 'a' || r > 'z') && r != '*' {
				return fmt.Errorf("key %q must start with a lowercase letter or '*'", key)
			}
			continue
		}
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-', r == '.', r == '*':
		default:
			return fmt.Errorf("key %q contains an invalid character %q", key, r)
		}
	}
	return nil
}

// validateSFString rejects a byte the sf-string grammar cannot carry. Only
// visible ASCII is representable; non-ASCII and control bytes are refused.
func validateSFString(value string) error {
	for i := range len(value) {
		if value[i] < 0x20 || value[i] > 0x7e {
			return fmt.Errorf("byte %#x is not allowed in a structured-field string", value[i])
		}
	}
	return nil
}

// writeSFString writes a quoted sf-string, escaping the two bytes the grammar
// requires. validateSFString has already refused everything else.
func writeSFString(b *strings.Builder, value string) {
	b.WriteByte('"')
	for i := range len(value) {
		if value[i] == '"' || value[i] == '\\' {
			b.WriteByte('\\')
		}
		b.WriteByte(value[i])
	}
	b.WriteByte('"')
}
