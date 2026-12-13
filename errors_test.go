package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestDownloadFailuresReturnExpectedStatusAndRetryCount(t *testing.T) {
	for _, tc := range []struct {
		name, settings string
		status         int
		calls          int32
	}{
		{"timeout before headers", "timeout: 200ms", 504, 1},
		{"timeout during body", "timeout: 200ms", 504, 1},
		{"interrupted then success", "", 200, 2},
		{"connection closed", "", 502, 2},
		{"interrupted body", "", 502, 2},
		{"invalid image", "", 502, 1},
		{"oversized body", "max_bytes: 6", 413, 1},
		{"no retries", "retries: 0", 502, 1},
		{"extra retries", "retries: 2", 502, 3},
		{"missing", "", 404, 1},
		{"unavailable", "", 502, 1},
		{"write failure", "", 500, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				switch tc.name {
				case "timeout before headers", "timeout during body":
					if tc.name == "timeout during body" {
						w.Header().Set("Content-Type", "image/png")
						fmt.Fprint(w, "partial")
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
				case "interrupted then success", "interrupted body":
					if n == 1 || tc.name == "interrupted body" {
						w.Header().Set("Content-Length", "1024")
						w.Header().Set("Content-Type", "image/png")
						fmt.Fprint(w, "partial")
						return
					}
					serveImage(w, r)
				case "invalid image", "oversized body":
					w.Header().Set("Content-Type", "image/png")
					w.(http.Flusher).Flush()
					fmt.Fprint(w, "<html>error</html>")
				case "missing":
					http.NotFound(w, r)
				case "unavailable":
					w.WriteHeader(http.StatusServiceUnavailable)
				case "write failure":
					serveImage(w, r)
				default:
					panic(http.ErrAbortHandler)
				}
			}))
			defer origin.Close()
			dir := t.TempDir()
			file := filepath.Join(t.TempDir(), "config.yaml")
			write(t, file, fmt.Sprintf("%s\nsites:\n  shop.local:\n    source: %s\n    upload: %s\n", tc.settings, origin.URL, dir))
			cfg, err := loadConfig(file)
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.close()
			if tc.name == "write failure" {
				write(t, filepath.Join(dir, "images"), "blocked")
			}
			res := getResource(newServer(cfg, nil).Handler, "images/photo.png")
			if res.Code != tc.status || calls.Load() != tc.calls {
				t.Fatalf("status %d, calls %d", res.Code, calls.Load())
			}
			if tc.status == 200 {
				copy, err := os.ReadFile(filepath.Join(dir, "images", "photo.png"))
				if res.Body.String() != imageBytes || err != nil || string(copy) != imageBytes {
					t.Fatalf("unexpected response or saved copy after retry, read error %v", err)
				}
				assertEntryCount(t, dir, 1)
			} else if tc.status != 500 {
				assertEntryCount(t, dir, 0)
			}
		})
	}
}
