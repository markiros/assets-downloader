package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func siteConfig(t *testing.T, a, b string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "config.yaml")
	write(t, file, fmt.Sprintf(`sites:
  a.local:
    aliases: [www.a.local]
    source: http://origin.local/a
    upload: %s
    exclude: [/upload/private/]
  b.local:
    source: http://origin.local/b
    paths:
      /upload/: %s
      /images/: %s/images
`, a, b, b))
	return file
}

func siteHandler(t *testing.T, file string, source http.HandlerFunc) http.Handler {
	t.Helper()
	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cfg.close)
	return newServer(cfg, localTransport(source)).Handler
}

func siteGet(h http.Handler, url string) int {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://"+url, nil))
	return w.Code
}

func TestAliasesShareSiteCacheAndRespectExclusions(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	var calls atomic.Int32
	h := siteHandler(t, siteConfig(t, a, b), func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/a/upload/missing.png":
			w.WriteHeader(404)
		case "/a/upload/x.png", "/b/upload/missing.png", "/b/images/y.png":
			serveImage(w, r)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	})
	for _, tc := range []struct {
		url  string
		code int
	}{
		{"WWW.a.local:8080/upload/x.png", 200},
		{"a.local/upload/missing.png", 404},
		{"www.a.local/upload/missing.png?v=2", 404},
		{"b.local/upload/missing.png", 200},
		{"b.local/images/y.png", 200},
		{"unknown.local/upload/x.png", 404},
		{"www.a.local/upload/private/x.png", 404},
	} {
		if code := siteGet(h, tc.url); code != tc.code {
			t.Errorf("%s: got %d, want %d", tc.url, code, tc.code)
		}
	}
	if calls.Load() != 4 {
		t.Errorf("source calls: %d", calls.Load())
	}
	for _, file := range []string{a + "/x.png", b + "/missing.png", b + "/images/y.png"} {
		if data, err := os.ReadFile(file); err != nil || string(data) != imageBytes {
			t.Errorf("bad copy %s: %v", file, err)
		}
	}
}

func TestSharedLinksWarnAndKeepFirstPublishedCopy(t *testing.T) {
	dir := t.TempDir()
	a, b := t.TempDir()+"/a", t.TempDir()+"/b"
	linkDirectory(t, dir, a)
	linkDirectory(t, dir, b)
	file := siteConfig(t, a, b)
	var warnings strings.Builder
	if run([]string{"validate", "--config", file}, io.Discard, &warnings) != 0 || !strings.Contains(warnings.String(), "Warning:") {
		t.Errorf("warnings: %q", warnings.String())
	}
	started, release := make(chan struct{}), make(chan struct{})
	second := testPNG(2)
	h := siteHandler(t, file, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a/upload/x.png" {
			close(started)
			<-release
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("ETag", "\"discarded\"")
			w.Header().Set("Content-Disposition", "attachment; filename=discarded.png")
			io.WriteString(w, second)
			return
		}
		serveImage(w, r)
	})
	get := func(host string) *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		h.ServeHTTP(res, httptest.NewRequest("GET", "http://"+host+"/upload/x.png", nil))
		return res
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- get("a.local") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("first request did not start")
	}
	winner := get("b.local")
	close(release)
	for _, response := range []*httptest.ResponseRecorder{winner, <-done} {
		if response.Code != 200 || response.Body.String() != imageBytes {
			t.Errorf("response %d, body size %d, want the first published copy (%d bytes)", response.Code, response.Body.Len(), len(imageBytes))
		}
		if got := response.Header().Get("Content-Length"); got != fmt.Sprint(len(imageBytes)) {
			t.Errorf("Content-Length = %q, want %d", got, len(imageBytes))
		}
		for _, header := range []string{"Content-Type", "Content-Length", "Last-Modified", "ETag", "Content-Disposition"} {
			if response.Header().Get(header) != winner.Header().Get(header) {
				t.Errorf("%s = %q, want %q", header, response.Header().Get(header), winner.Header().Get(header))
			}
		}
	}
	if data, err := os.ReadFile(dir + "/x.png"); err != nil || string(data) != imageBytes {
		t.Fatalf("first copy lost: %v", err)
	}
}

func TestInstallAlwaysWarnsOnlyForSharedDirectoriesWithDifferentSources(t *testing.T) {
	dir, link := t.TempDir(), t.TempDir()+"/link"
	linkDirectory(t, dir, link)
	var live liveHandler
	defer live.replace(nil)
	var logs strings.Builder
	m := newMonitor(&logs)
	for _, tc := range []struct {
		dir, source string
		wantWarning bool
	}{
		{dir, "http://origin.local/private-token", true},
		{link, "http://origin.local/private-token", true},
		{link, "http://origin.local/a", false},
		{t.TempDir(), "http://origin.local/private-token", false},
	} {
		file := siteConfig(t, dir, tc.dir)
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		write(t, file, "log_level: error\n"+strings.ReplaceAll(string(data), "http://origin.local/b", tc.source))
		cfg, err := loadConfig(file)
		if err != nil {
			t.Fatal(err)
		}
		logs.Reset()
		logger := live.install(cfg, m)
		logger.Warn("ordinary warning")
		got := logs.String()
		if strings.Contains(got, "ordinary warning") || strings.Contains(got, "private-token") ||
			strings.Contains(got, "different sources") != tc.wantWarning {
			t.Errorf("directory %s, want warning %t, logs %q", tc.dir, tc.wantWarning, got)
		}
	}
}
