package gearbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// TokenSource returns the bearer token for one request. It is called on every
// attempt, so a projected ServiceAccount token is re-read rather than cached.
type TokenSource func(context.Context) (string, error)

// StaticToken returns a TokenSource that always returns token.
func StaticToken(token string) TokenSource {
	return func(context.Context) (string, error) {
		if token == "" {
			return "", errors.New("gearbox: empty bearer token")
		}
		return token, nil
	}
}

// TokenFile returns a TokenSource that reads tokenPath on every call. It is the
// projected ServiceAccount token case: the kubelet rotates the file.
func TokenFile(tokenPath string) TokenSource {
	return func(context.Context) (string, error) {
		data, err := os.ReadFile(tokenPath)
		if err != nil {
			return "", fmt.Errorf("gearbox: read token file: %w", err)
		}
		token := strings.TrimSpace(string(data))
		if token == "" {
			return "", fmt.Errorf("gearbox: token file %s is empty", tokenPath)
		}
		return token, nil
	}
}
