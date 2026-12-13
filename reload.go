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
	handler  http.Handler
	requests sync.WaitGroup
	close    func()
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
	logger := m.logger(cfg)
	cfg.sharedWarnings(func(msg string) {
		// Directory conflicts must remain visible even at log_level: error.
		warningConfig := cfg
		warningConfig.LogLevel = "warn"
		m.logger(warningConfig).Warn(msg)
	})
	tr := sourceTransport(cfg)
	h.replace(&activeConfig{
		handler: downloadHandler(cfg, tr, m),
		close: func() {
			tr.CloseIdleConnections()
			cfg.close()
		},
	})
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
