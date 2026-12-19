package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// streamMarkers are the fault and timing markers a prompt's last user text
// selects. Ids are unique per scenario; the server claims each id once.
type streamMarkers struct {
	ErrorID string
	CutID   string
	HoldID  string
	Pause   time.Duration
	Silence time.Duration
	Tool    bool
}

var (
	streamIDRE    = regexp.MustCompile(`STREAM_(ERROR|CUT|HOLD):([A-Za-z0-9_-]+)`)
	streamDelayRE = regexp.MustCompile(`STREAM_(PAUSE|SILENCE)_([0-9]+)`)
)

func parseStreamMarkers(text string) streamMarkers {
	var m streamMarkers
	for _, match := range streamIDRE.FindAllStringSubmatch(text, -1) {
		switch match[1] {
		case "ERROR":
			m.ErrorID = match[2]
		case "CUT":
			m.CutID = match[2]
		case "HOLD":
			m.HoldID = match[2]
		}
	}
	m.Tool = strings.Contains(text, "STREAM_TOOL")
	for _, match := range streamDelayRE.FindAllStringSubmatch(text, -1) {
		n, err := strconv.Atoi(match[2])
		if err != nil || n <= 0 {
			continue
		}
		switch match[1] {
		case "PAUSE":
			m.Pause = time.Duration(n) * time.Millisecond
		case "SILENCE":
			m.Silence = time.Duration(n) * time.Second
		}
	}
	return m
}

// sseWriter writes Server-Sent Events frames and flushes each one.
type sseWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func newSSEWriter(w http.ResponseWriter) *sseWriter {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	return &sseWriter{w: w, f: f}
}

func (s *sseWriter) event(name string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, data); err != nil {
		return err
	}
	if s.f != nil {
		s.f.Flush()
	}
	return nil
}

// silence writes keepalive pings for d without emitting any content.
func (s *sseWriter) silence(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	deadline := time.Now().Add(d)
	for {
		if err := s.event("ping", map[string]string{"type": "ping"}); err != nil {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil
		}
		if !sleepContext(ctx, min(remaining, time.Second)) {
			return ctx.Err()
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func splitFragments(s string) []string {
	if len(s) < 2 {
		return []string{s}
	}
	mid := len(s) / 2
	for mid > 0 && !utf8.RuneStart(s[mid]) {
		mid--
	}
	return []string{s[:mid], s[mid:]}
}

// claim records the first request carrying a marker key and reports whether it
// was the first, so later requests with the same id succeed normally.
func (s *server) claim(marker string) bool {
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	if s.claimed[marker] {
		return false
	}
	s.claimed[marker] = true
	return true
}
