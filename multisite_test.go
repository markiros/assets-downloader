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
			io.WriteString(w, second)
			return
		}
		serveImage(w, r)
	})
	done := make(chan int, 1)
	go func() { done <- siteGet(h, "a.local/upload/x.png") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("first request did not start")
	}
	code := siteGet(h, "b.local/upload/x.png")
	close(release)
	if slow := <-done; slow != 200 || code != 200 {
		t.Fatalf("responses %d %d", slow, code)
	}
	if data, err := os.ReadFile(dir + "/x.png"); err != nil || string(data) != imageBytes {
		t.Fatalf("first copy lost: %v", err)
	}
}
