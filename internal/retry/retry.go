// Package retry is the single source for how the clients classify a problem
// type: whether they retry it automatically. The Go and Python clients are
// tested against this table, and docsgen renders it.
package retry

import (
	_ "embed"
	"encoding/json"
)

// Entry is one problem type's client retry classification.
type Entry struct {
	Status    int    `json:"status"`
	Automatic bool   `json:"automatic"`
	Why       string `json:"why"`
}

//go:embed retryability.json
var data []byte

var entries map[string]Entry

func init() {
	if err := json.Unmarshal(data, &entries); err != nil {
		panic("retry: " + err.Error())
	}
}

// Entries returns the table. Callers must not modify it.
func Entries() map[string]Entry { return entries }

// Lookup returns the classification of one problem type.
func Lookup(name string) (Entry, bool) {
	entry, ok := entries[name]
	return entry, ok
}
