package main

import (
	"os"
	"path/filepath"
)

// publishPinned copies the shipped skill and the vendored OpenAPI document
// into the site source, so the site serves the exact pinned SDK files the
// docs describe.
func publishPinned(skillPath, skillDir, specPath, specOut string) error {
	skill, err := os.ReadFile(skillPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), skill, 0o644); err != nil {
		return err
	}
	spec, err := os.ReadFile(specPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(specOut), 0o755); err != nil {
		return err
	}
	return os.WriteFile(specOut, spec, 0o644)
}
