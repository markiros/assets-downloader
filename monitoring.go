package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

type statistics struct {
	Uptime    int64 `json:"uptime_seconds"`
	Sites     int   `json:"sites"`
	Downloads int64 `json:"downloads"`
	Bytes     int64 `json:"bytes_downloaded"`
	Active    int64 `json:"active_downloads"`
	NotFound  int64 `json:"not_found"`
	Errors    int64 `json:"errors"`
}

type monitor struct {
	started time.Time
	mu      sync.Mutex
	stats   statistics
	logs    lockedWriter
}

// Loggers from different configurations may write concurrently during reload.
type lockedWriter struct {
	mu  sync.Mutex
	out io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}

func newMonitor(out io.Writer) *monitor {
	return &monitor{started: time.Now(), logs: lockedWriter{out: out}}
}

func (m *monitor) logger(cfg Config) *slog.Logger {
	levels := map[string]slog.Level{"debug": slog.LevelDebug, "info": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError}
	opts := &slog.HandlerOptions{Level: levels[cfg.LogLevel]}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(&m.logs, opts))
	}
	return slog.New(slog.NewTextHandler(&m.logs, opts))
}

func (m *monitor) probe(w http.ResponseWriter, r *http.Request, sites int) {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !peer.Addr().IsLoopback() {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.URL.Path == "/health" {
		io.WriteString(w, "{\"status\":\"ok\"}\n")
		return
	}
	m.mu.Lock()
	snapshot := m.stats
	m.mu.Unlock()
	snapshot.Sites = sites
	snapshot.Uptime = int64(time.Since(m.started) / time.Second)
	json.NewEncoder(w).Encode(snapshot)
}

func (m *monitor) startDownload() {
	m.mu.Lock()
	m.stats.Active++
	m.mu.Unlock()
}

func (m *monitor) finishDownload(result downloadResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stats.Active--
	if result.status == http.StatusOK {
		m.stats.Downloads++
		m.stats.Bytes += int64(len(result.data))
	}
}

func (m *monitor) record(ctx context.Context, log *slog.Logger, start time.Time, result downloadResult) {
	level := slog.LevelInfo
	switch {
	case result.status == http.StatusNotFound:
		level = slog.LevelWarn
		m.mu.Lock()
		m.stats.NotFound++
		m.mu.Unlock()
	case result.status >= 400:
		level = slog.LevelError
		m.mu.Lock()
		m.stats.Errors++
		m.mu.Unlock()
	}
	log.Log(ctx, level, "request completed", "result", result.status, "size", len(result.data), "duration_ms", time.Since(start).Milliseconds())
}
