package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"
)

type activeConfig struct {
	version     uint64
	generations map[string]uint64
	pool        *downloads
	cfg         Config
	handler     http.Handler
	requests    sync.WaitGroup
	close       func()
}

type liveHandler struct {
	mu      sync.Mutex
	current *activeConfig
}

func (h *liveHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	active := h.current
	if active != nil {
		active.requests.Add(1)
	}
	h.mu.Unlock()
	if active == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer active.requests.Done()
	active.handler.ServeHTTP(w, r)
}

func (h *liveHandler) replace(next *activeConfig) {
	h.mu.Lock()
	old := h.current
	if next != nil {
		next.pool.configure(next.cfg)
	}
	h.current = next
	h.mu.Unlock()
	// After the swap no new request can acquire the previous roots.
	if old != nil {
		go func() {
			old.requests.Wait()
			old.close()
		}()
	}
}

func (h *liveHandler) install(cfg Config, m *monitor) *slog.Logger {
	return h.installTransport(cfg, m, sourceTransport(cfg))
}

func (h *liveHandler) installTransport(cfg Config, m *monitor, tr *http.Transport) *slog.Logger {
	logger := m.logger(cfg)
	cfg.sharedWarnings(func(msg string) {
		// Directory conflicts must remain visible even at log_level: error.
		warningConfig := cfg
		warningConfig.LogLevel = "warn"
		m.logger(warningConfig).Warn(msg)
	})

	h.mu.Lock()
	old := h.current
	h.mu.Unlock()
	next := &activeConfig{cfg: cfg, generations: make(map[string]uint64)}
	if old == nil {
		next.pool = newDownloads(cfg)
	} else {
		next.pool = old.pool
		next.version = old.version + 1
		// A late 404 from an old source must never reach the new site.
		for host, site := range cfg.Sites {
			prior, ok := old.cfg.Sites[host]
			if ok && prior.Source == site.Source && prior.username == site.username && prior.password == site.password {
				next.generations[host] = old.generations[host]
			} else {
				next.generations[host] = next.version
			}
		}
	}
	next.handler = next.pool.handler(cfg, tr, m, next.generations)
	next.close = func() {
		tr.CloseIdleConnections()
		cfg.close()
	}
	h.replace(next)
	return logger
}

func listenHTTP(srv *http.Server, ln net.Listener) <-chan error {
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	return done
}

func serveConfig(ctx context.Context, file string, cfg Config, ln net.Listener, out io.Writer, interval time.Duration) error {
	var live liveHandler
	m := newMonitor(out)
	logger := live.install(cfg, m)
	defer live.replace(nil)
	srv := httpServer(cfg.Listen, &live)
	defer srv.Close()
	done := listenHTTP(srv, ln)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastError string
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-done:
			return err
		case <-ticker.C:
		}
		files, err := readConfigFiles(file)
		if err == nil && slices.Equal(files, cfg.files) {
			lastError = ""
			continue
		}
		var next Config
		if err == nil {
			next, err = parseConfig(files)
		}
		var replacement net.Listener
		if err == nil && next.Listen != cfg.Listen {
			replacement, err = net.Listen("tcp", next.Listen)
			if err != nil {
				next.close()
			}
		}
		if err != nil {
			if err.Error() != lastError {
				logger.Error("reload failed", "error", err.Error())
				lastError = err.Error()
			}
			continue
		}
		lastError = ""
		logger = live.install(next, m)
		logger.Info("configuration reloaded", "sites", len(next.Sites))
		cfg = next
		if replacement != nil {
			ln.Close()
			ln = replacement
			done = listenHTTP(srv, ln)
		}
	}
}
