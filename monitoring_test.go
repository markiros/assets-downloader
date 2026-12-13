package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

func localProbe(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.RemoteAddr = "[::1]:54321"
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != 200 {
		t.Fatalf("%s: status %d", path, res.Code)
	}
	return res
}

func readStats(t *testing.T, h http.Handler) map[string]int64 {
	t.Helper()
	var got map[string]int64
	if err := json.Unmarshal(localProbe(t, h, "/stats").Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"uptime_seconds", "sites", "downloads", "bytes_downloaded", "active_downloads", "not_found", "errors"} {
		if _, ok := got[key]; !ok {
			t.Errorf("missing %s", key)
		}
	}
	return got
}

func TestMonitoringIsLocalAndCountsDownloadsAndFailures(t *testing.T) {
	source := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upload/missing.png":
			w.WriteHeader(404)
		case "/upload/error.png":
			w.WriteHeader(500)
		default:
			serveImage(w, r)
		}
	}
	srv, _ := newTestServer(t, source, "")
	h := srv.Handler
	for _, path := range []string{"/health", "/stats"} {
		if got := serveTestRequest(h, "GET", path).Code; got != 404 {
			t.Errorf("external %s: %d", path, got)
		}
	}
	localProbe(t, h, "/health")
	serveTestRequest(h, "HEAD", imagePath)
	serveTestRequest(h, "GET", imagePath)
	serveTestRequest(h, "GET", "/upload/missing.png")
	serveTestRequest(h, "GET", "/upload/error.png")
	got := readStats(t, h)
	if got["sites"] != 1 || got["downloads"] != 1 || got["bytes_downloaded"] != int64(len(imageBytes)) || got["not_found"] != 1 || got["errors"] != 1 || got["active_downloads"] != 0 {
		t.Fatal(got)
	}
	next, _ := newTestServer(t, source, "")
	if fresh := readStats(t, next.Handler); fresh["downloads"] != 0 || fresh["errors"] != 0 || fresh["not_found"] != 0 {
		t.Fatal(fresh)
	}
}

func TestRequestLogsRespectLevelAndNeverIncludeCredentials(t *testing.T) {
	for _, tc := range []struct {
		format, level string
		want          []string
	}{
		{"json", "debug", []string{"DEBUG", "INFO", "DEBUG", "WARN", "DEBUG", "ERROR"}},
		{"text", "info", []string{"INFO", "WARN", "ERROR"}},
		{"json", "warn", []string{"WARN", "ERROR"}},
		{"text", "error", []string{"ERROR"}},
	} {
		t.Run(tc.format+"/"+tc.level, func(t *testing.T) {
			t.Setenv("LOG_USER", "SECRET_USER")
			t.Setenv("LOG_PASS", "SECRET_PASS")
			dir := t.TempDir()
			file := filepath.Join(dir, "config.yaml")
			write(t, file, fmt.Sprintf("log_level: %s\nlog_format: %s\nsites:\n  shop.local:\n    source: http://origin.local/SECRET_SOURCE\n    upload: %s\n    auth: {username: '${LOG_USER}', password: '${LOG_PASS}'}\n", tc.level, tc.format, dir))
			cfg, err := loadConfig(file)
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.close()
			tr := localTransport(func(w http.ResponseWriter, r *http.Request) {
				switch path.Base(r.URL.Path) {
				case "missing.png":
					w.WriteHeader(404)
				case "error.png":
					http.Error(w, "SECRET_BODY", 500)
				default:
					serveImage(w, r)
				}
			})
			var buf bytes.Buffer
			h := downloadHandler(cfg, tr, newMonitor(&buf))
			for _, name := range []string{"ok.png", "missing.png", "error.png"} {
				req := httptest.NewRequest("GET", "http://shop.local/upload/"+name+"?key=SECRET_QUERY", nil)
				req.Header.Set("Authorization", "Bearer SECRET_HEADER")
				req.Header.Set("Cookie", "key=SECRET_COOKIE")
				h.ServeHTTP(httptest.NewRecorder(), req)
			}
			if strings.Contains(buf.String(), "SECRET") || strings.Contains(buf.String(), base64.StdEncoding.EncodeToString([]byte("SECRET_USER:SECRET_PASS"))) {
				t.Fatal("secret in logs")
			}
			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			if len(lines) != len(tc.want) {
				t.Fatalf("unexpected logs %s", buf.String())
			}
			for i, line := range lines {
				if tc.format == "json" {
					var entry map[string]any
					if err := json.Unmarshal([]byte(line), &entry); err != nil {
						t.Fatal(err)
					}
					if entry["level"] != tc.want[i] || entry["site"] != "shop.local" || entry["path"] == nil {
						t.Error(line)
					}
					if tc.want[i] != "DEBUG" && (entry["result"] == nil || entry["duration_ms"] == nil) {
						t.Error(line)
					}
					if tc.want[i] == "INFO" && entry["size"] != float64(len(imageBytes)) {
						t.Error(line)
					}
				} else if !strings.Contains(line, "level="+tc.want[i]) || !strings.Contains(line, "site=shop.local") || !strings.Contains(line, "duration_ms=") {
					t.Error(line)
				}
			}
		})
	}
}
