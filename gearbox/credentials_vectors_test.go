package gearbox

import (
	"encoding/json"
	"os"
	"testing"
)

// The credential-header vectors are shared with the Python package: both
// clients must serialise the RFC 9651 dictionary byte for byte. Keeping them in
// one file means a change to either serialiser fails the other package too.
type credentialVector struct {
	Name        string `json:"name"`
	Credentials []struct {
		Provider string `json:"provider"`
		Type     string `json:"type"`
		Value    string `json:"value"`
	} `json:"credentials"`
	Header string `json:"header"`
	Error  bool   `json:"error"`
}

func TestSharedCredentialVectors(t *testing.T) {
	data, err := os.ReadFile("../testdata/credentials.json")
	if err != nil {
		t.Fatalf("read the shared credential vectors: %v", err)
	}
	var vectors []credentialVector
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatalf("decode the shared credential vectors: %v", err)
	}
	if len(vectors) == 0 {
		t.Fatal("the shared credential vectors are empty")
	}
	for _, vector := range vectors {
		t.Run(vector.Name, func(t *testing.T) {
			credentials := make(Credentials, len(vector.Credentials))
			for _, entry := range vector.Credentials {
				credentials[entry.Provider] = vectorCredential(t, entry.Type, entry.Value)
			}
			got, err := credentials.header()
			if vector.Error {
				if err == nil {
					t.Fatalf("header() = %q, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("header(): %v", err)
			}
			if got != vector.Header {
				t.Fatalf("header() = %q, want %q", got, vector.Header)
			}
		})
	}
}

func vectorCredential(t *testing.T, typ, value string) Credential {
	t.Helper()
	switch typ {
	case string(CredentialAPIKey):
		return APIKey(value)
	case string(CredentialBedrockShortTerm):
		return BedrockShortTermKey(value)
	case string(CredentialFederated):
		return FederatedToken(value)
	default:
		credential, err := NewCredential(CredentialType(typ), value)
		if err != nil {
			t.Fatalf("NewCredential(%q): %v", typ, err)
		}
		return credential
	}
}
