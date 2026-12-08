package gearbox

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestCredentialsHeader(t *testing.T) {
	tests := []struct {
		name    string
		creds   Credentials
		want    string
		wantErr bool
	}{
		{name: "empty", creds: nil, want: ""},
		{
			name:  "single",
			creds: Credentials{"anthropic": APIKey("sk-ant")},
			want:  `anthropic="sk-ant";type="api-key"`,
		},
		{
			name:  "sorted providers",
			creds: Credentials{"openai": APIKey("sk"), "anthropic": APIKey("ak")},
			want:  `anthropic="ak";type="api-key", openai="sk";type="api-key"`,
		},
		{
			name:  "sf-string escaping",
			creds: Credentials{"anthropic": APIKey(`a"b\c`)},
			want:  `anthropic="a\"b\\c";type="api-key"`,
		},
		{
			name:  "token-shaped value is quoted as a string",
			creds: Credentials{"anthropic": APIKey("abc")},
			want:  `anthropic="abc";type="api-key"`,
		},
		{
			name:  "byte-sequence-shaped value is quoted as a string",
			creds: Credentials{"anthropic": APIKey(":YWJj:")},
			want:  `anthropic=":YWJj:";type="api-key"`,
		},
		{
			name:  "key grammar allows * and punctuation",
			creds: Credentials{"a.b-c_d*1": APIKey("v")},
			want:  `a.b-c_d*1="v";type="api-key"`,
		},
		{
			name:  "bedrock type",
			creds: Credentials{"bedrock": BedrockShortTermKey("key")},
			want:  `bedrock="key";type="bedrock-short-term"`,
		},
		{
			name:  "federated type",
			creds: Credentials{"anthropic": FederatedToken("token")},
			want:  `anthropic="token";type="federated"`,
		},
		{
			name:  "unknown type is forwarded",
			creds: Credentials{"anthropic": mustCredential(t, "future-type", "v")},
			want:  `anthropic="v";type="future-type"`,
		},
		{name: "uppercase key", creds: Credentials{"Anthropic": APIKey("v")}, wantErr: true},
		{name: "key starts with a digit", creds: Credentials{"1x": APIKey("v")}, wantErr: true},
		{name: "empty key", creds: Credentials{"": APIKey("v")}, wantErr: true},
		{name: "space in key", creds: Credentials{"a b": APIKey("v")}, wantErr: true},
		{name: "empty value", creds: Credentials{"anthropic": APIKey("")}, wantErr: true},
		{name: "newline in value", creds: Credentials{"anthropic": APIKey("a\nb")}, wantErr: true},
		{name: "non-ASCII value", creds: Credentials{"anthropic": APIKey("café")}, wantErr: true},
		{
			name:    "control byte in type",
			creds:   Credentials{"anthropic": mustCredential(t, "api\tkey", "v")},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.creds.header()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("header() = %q, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("header(): %v", err)
			}
			if got != tt.want {
				t.Fatalf("header() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCredentialsRedactEveryFormattingPath(t *testing.T) {
	const secret = "super-secret-value"
	creds := Credentials{"anthropic": APIKey(secret)}
	cred := creds["anthropic"]

	client, err := New("https://gearbox", StaticToken("token"), WithCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	renderings := []string{
		fmt.Sprint(creds),
		fmt.Sprintf("%v", creds),
		fmt.Sprintf("%s", creds),
		fmt.Sprintf("%#v", creds),
		fmt.Sprint(cred),
		fmt.Sprintf("%v", cred),
		fmt.Sprintf("%#v", cred),
		fmt.Sprint(client),
		fmt.Sprintf("%v", client),
		fmt.Sprintf("%+v", client),
		fmt.Sprintf("%#v", client),
		fmt.Sprint(*client),
		fmt.Sprintf("%+v", *client),
		fmt.Sprintf("%#v", *client),
		fmt.Sprintf("%+v", struct{ Client *Client }{client}),
		fmt.Sprintf("%+v", CreateResult{IdempotencyKey: "key", StatusCode: 200}),
		fmt.Sprintf("%+v", WithCredentials(creds)),
		fmt.Sprintf("%+v", &Error{Type: TypeURI("request_invalid"), Status: 400}),
	}
	encoded, err := json.Marshal(creds)
	if err != nil {
		t.Fatal(err)
	}
	renderings = append(renderings, string(encoded))

	var log bytes.Buffer
	slog.New(slog.NewTextHandler(&log, nil)).Info("credentials", "set", creds)
	renderings = append(renderings, log.String())

	var textLog, jsonLog bytes.Buffer
	slog.New(slog.NewTextHandler(&textLog, nil)).Info("client", "client", client, "credentials", creds)
	slog.New(slog.NewJSONHandler(&jsonLog, nil)).Info("client", "client", client, "credentials", creds)
	renderings = append(renderings, textLog.String(), jsonLog.String())

	for _, rendered := range renderings {
		if strings.Contains(rendered, secret) {
			t.Fatalf("a formatting path leaked the secret: %s", rendered)
		}
	}
}

func TestCredentialType(t *testing.T) {
	if got := APIKey("v").Type(); got != CredentialAPIKey {
		t.Fatalf("APIKey type = %q", got)
	}
	if got := BedrockShortTermKey("v").Type(); got != CredentialBedrockShortTerm {
		t.Fatalf("BedrockShortTermKey type = %q", got)
	}
	if got := FederatedToken("v").Type(); got != CredentialFederated {
		t.Fatalf("FederatedToken type = %q", got)
	}
}

func mustCredential(t *testing.T, typ CredentialType, value string) Credential {
	t.Helper()
	cred, err := NewCredential(typ, value)
	if err != nil {
		t.Fatal(err)
	}
	return cred
}
