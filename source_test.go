package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func sourceRequest(t *testing.T, source, options string) int {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")
	write(t, file, fmt.Sprintf("sites:\n  shop.local:\n    source: %s\n    upload: %s\n%s", source, dir, options))
	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.close()
	req := httptest.NewRequest("GET", "http://shop.local/upload/x.png", nil)
	req.Header.Set("Authorization", "Bearer browser")
	req.Header.Set("Cookie", "session=browser")
	w := httptest.NewRecorder()
	newServer(cfg, nil).Handler.ServeHTTP(w, req)
	return w.Code
}

func TestSourceAuthStaysOnOriginAndBlockedCDNIsNeverContacted(t *testing.T) {
	t.Setenv("SHOP_USER", "shop")
	t.Setenv("SHOP_PASSWORD", "password")
	const auth = "    auth: {username: '${SHOP_USER}', password: '${SHOP_PASSWORD}'}\n"
	var hits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		for _, key := range []string{"Authorization", "Cookie", "Referer"} {
			if r.Header.Get(key) != "" {
				t.Errorf("unexpected CDN header %s", key)
			}
		}
		serveImage(w, r)
	}))
	defer cdn.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "shop" || pass != "password" || r.Header.Get("Cookie") != "" {
			t.Error("wrong source credentials or forwarded cookie")
		}
		if r.URL.Path == "/upload/x.png" {
			http.Redirect(w, r, "/next?token=value", 302)
			return
		}
		http.Redirect(w, r, cdn.URL+"/image", 302)
	}))
	defer origin.Close()
	if code := sourceRequest(t, origin.URL, auth); code != 502 || hits.Load() != 0 {
		t.Errorf("blocked CDN: status %d, hits %d", code, hits.Load())
	}
	otherHost := strings.Replace(origin.URL, "127.0.0.1", "localhost", 1)
	for _, source := range []string{origin.URL, otherHost} {
		hits.Store(0)
		if code := sourceRequest(t, source, auth+"    allowed_redirect_hosts: [127.0.0.1]\n"); code != 200 || hits.Load() != 1 {
			t.Errorf("allowed CDN from %s: status %d, hits %d", source, code, hits.Load())
		}
	}
}

func TestFiveRedirectsSucceedAndSixthIsRejectedWithoutRetry(t *testing.T) {
	for _, n := range []int{5, 6} {
		var hits atomic.Int32
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
				t.Error("forwarded client credentials")
			}
			hops := strings.Count(r.URL.Path, "/step")
			if hops < n {
				http.Redirect(w, r, r.URL.Path+"/step", 307)
				return
			}
			serveImage(w, r)
		}))
		code := sourceRequest(t, origin.URL, "")
		origin.Close()
		want := 200
		if n == 6 {
			want = 502
		}
		if code != want || hits.Load() != 6 {
			t.Errorf("%d redirects: got %d and %d requests", n, code, hits.Load())
		}
	}
}

func TestSourcePreservesBasePathAndResourceName(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/мой каталог/upload/летний день.png" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		serveImage(w, r)
	}))
	defer origin.Close()
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")
	write(t, file, fmt.Sprintf("sites:\n  shop.local:\n    source: %s/мой каталог/\n    upload: %s\n", origin.URL, dir))
	invoke(t, true, "validate", "--config", file)
	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.close()
	res := serveTestRequest(newServer(cfg, nil).Handler, "GET", "/upload/летний%20день.png")
	if res.Code != http.StatusOK {
		t.Fatal(res.Code)
	}
}
