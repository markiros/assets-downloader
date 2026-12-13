package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func storageHandler(t *testing.T, dir string, source http.HandlerFunc) http.Handler {
	t.Helper()
	origin := httptest.NewServer(source)
	t.Cleanup(origin.Close)
	file := filepath.Join(t.TempDir(), "config.yaml")
	write(t, file, fmt.Sprintf("sites:\n  shop.local:\n    source: %s\n    upload: %s\n", origin.URL, dir))
	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cfg.close)
	return newServer(cfg, nil).Handler
}

func getResource(h http.Handler, p string) *httptest.ResponseRecorder {
	res := httptest.NewRecorder()
	h.ServeHTTP(res, httptest.NewRequest("GET", "http://shop.local/upload/"+p, nil))
	return res
}

func serveImage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	fmt.Fprint(w, imageBytes)
}

func linkDirectory(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

func TestRootLinkResolvedWhenLoadingConfig(t *testing.T) {
	original, other := t.TempDir(), t.TempDir()
	link := filepath.Join(t.TempDir(), "upload")
	linkDirectory(t, original, link)
	h := storageHandler(t, link, serveImage)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	linkDirectory(t, other, link)
	res := getResource(h, "img/%D1%8F%201.png")
	data, err := os.ReadFile(filepath.Join(original, "img", "я 1.png"))
	if res.Code != 200 || err != nil || string(data) != imageBytes {
		t.Fatalf("status %d, copy %q, error %v", res.Code, data, err)
	}
	assertNoUpload(t, filepath.Join(other, "img"))
}

func TestUnsafePathRejectedBeforeDownload(t *testing.T) {
	dir := t.TempDir()
	h := storageHandler(t, dir, func(http.ResponseWriter, *http.Request) { t.Error("unexpected source request") })
	for _, p := range []string{"file.exe", "file.png.php", "../outside.png", "%2e%2e/outside.png", "a%2f..%2f..%2foutside.png", "..%5Coutside.png", "abc%00.png", "a//test.png"} {
		if res := getResource(h, p); res.Code != 404 {
			t.Errorf("%s: status %d", p, res.Code)
		}
	}
}

func TestNestedLinksCannotEscapeSection(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	h := storageHandler(t, dir, serveImage)
	linkDirectory(t, other, filepath.Join(dir, "escape"))
	linkDirectory(t, filepath.Join(other, "target.png"), filepath.Join(dir, "file.png"))
	write(t, filepath.Join(dir, "original.png"), imageBytes)
	linkDirectory(t, "original.png", filepath.Join(dir, "alias.png"))
	for _, p := range []string{"escape/a/test.png", "file.png", "alias.png"} {
		if res := getResource(h, p); res.Code != 500 {
			t.Errorf("%s: status %d", p, res.Code)
		}
	}
	assertEntryCount(t, other, 0)
	assertEntryCount(t, dir, 4)
}

func assertEntryCount(t *testing.T, dir string, want int) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != want {
		t.Fatalf("unexpected files %v, error %v", entries, err)
	}
}

func TestMissingSectionCannotBeRedirectedByLink(t *testing.T) {
	parent := t.TempDir()
	other := filepath.Join(parent, "other")
	if err := os.Mkdir(other, 0755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "upload")
	h := storageHandler(t, dir, serveImage)
	linkDirectory(t, "other", dir)
	if res := getResource(h, "test.png"); res.Code != 500 {
		t.Errorf("status %d", res.Code)
	}
	assertEntryCount(t, other, 0)
}

func TestConcurrentDownloadsPublishOneCompleteCopy(t *testing.T) {
	dir := t.TempDir()
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	largePNG := func(seed byte) string {
		img := image.NewRGBA(image.Rect(0, 0, 256, 256))
		rand.NewChaCha8([32]byte{seed}).Read(img.Pix)
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	first := largePNG(2)
	second := largePNG(3)
	dates := map[string]string{
		first:  "Fri, 04 Mar 2022 05:06:07 GMT",
		second: "Sat, 05 Mar 2022 05:06:07 GMT",
	}
	results := make(chan *httptest.ResponseRecorder, 2)
	for body, date := range dates {
		h := storageHandler(t, dir, func(w http.ResponseWriter, _ *http.Request) {
			ready <- struct{}{}
			<-release
			w.Header().Set("Last-Modified", date)
			fmt.Fprint(w, body)
		})
		go func() { results <- getResource(h, "cache/file.png") }()
	}
	<-ready
	<-ready
	close(release)
	cache := filepath.Join(dir, "cache")
	var copies []*httptest.ResponseRecorder
	for range 2 {
		res := <-results
		if res.Code != http.StatusOK {
			t.Fatalf("status %d", res.Code)
		}
		copies = append(copies, res)
	}
	file := filepath.Join(cache, "file.png")
	data, err := os.ReadFile(file)
	if err != nil || (string(data) != first && string(data) != second) {
		t.Fatalf("incomplete copy (%d bytes): %v", len(data), err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	date := dates[string(data)]
	if got := info.ModTime().UTC().Format(http.TimeFormat); got != date {
		t.Fatalf("local copy Last-Modified = %q, want %q", got, date)
	}
	for _, res := range copies {
		if res.Body.String() != string(data) || res.Header().Get("Last-Modified") != date {
			t.Errorf("response has %d bytes and Last-Modified %q, want published copy and %q",
				res.Body.Len(), res.Header().Get("Last-Modified"), date)
		}
	}
	assertEntryCount(t, cache, 1)
	assertEntryCount(t, dir, 1)
}

func TestExistingCopySurvivesDownload(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file.png")
	write(t, file, "original")
	h := storageHandler(t, dir, func(http.ResponseWriter, *http.Request) {
		t.Error("existing copy triggered a source request")
	})
	if res := getResource(h, "file.png"); res.Code != 200 || res.Body.String() != "original" {
		t.Fatalf("status %d, response %q", res.Code, res.Body.String())
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "original" {
		t.Fatalf("copy %q, error %v", data, err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	assertEntryCount(t, dir, 0)
}

func TestGETWritesTemporaryFileBeforeSourceFinishes(t *testing.T) {
	chunk := strings.Repeat(imageBytes, 1024)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		srv, upload := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, chunk)
			w.(http.Flusher).Flush()
			<-release
			io.WriteString(w, chunk)
		}, "")
		if err := os.Mkdir(upload, 0755); err != nil {
			t.Fatal(err)
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- getResource(srv.Handler, "file.png") }()
		synctest.Wait()
		entries, err := os.ReadDir(upload)
		if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".download-") {
			t.Errorf("expected a temporary file before publication, entries %v, error %v", entries, err)
		} else if data, err := os.ReadFile(filepath.Join(upload, entries[0].Name())); err != nil || len(data) == 0 || !strings.HasPrefix(chunk, string(data)) {
			t.Errorf("temporary file does not contain a prefix of the source response: %d bytes, %v", len(data), err)
		}
		close(release)
		res := <-done
		if res.Code != 200 || res.Body.String() != chunk+chunk {
			t.Errorf("response %d, body size %d", res.Code, res.Body.Len())
		}
		data, err := os.ReadFile(filepath.Join(upload, "file.png"))
		if err != nil || string(data) != chunk+chunk {
			t.Errorf("published bytes %d, error %v", len(data), err)
		}
		assertEntryCount(t, upload, 1)
	})
}

func TestDisconnectedClientLeavesDownloadAvailableToOtherRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		srv, upload := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, imageBytes[:20])
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				t.Error("source request canceled before the download finished")
			case <-release:
				io.WriteString(w, imageBytes[20:])
			}
		}, "")
		ctx, disconnect := context.WithCancel(t.Context())
		first := make(chan struct{})
		go func() {
			srv.Handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "http://shop.local/upload/file.png", nil))
			close(first)
		}()
		synctest.Wait()
		if calls.Load() != 1 {
			t.Error("expected the first download to be in progress")
		}
		disconnect()
		second := make(chan *httptest.ResponseRecorder, 1)
		go func() { second <- getResource(srv.Handler, "file.png") }()
		synctest.Wait()
		close(release)
		res := <-second
		<-first
		if res.Code != 200 || res.Body.String() != imageBytes {
			t.Errorf("second response %d, body size %d", res.Code, res.Body.Len())
		}
		if res := getResource(srv.Handler, "file.png"); res.Code != 200 || res.Body.String() != imageBytes {
			t.Errorf("response after publication: %d, body size %d", res.Code, res.Body.Len())
		}
		if calls.Load() != 1 {
			t.Errorf("source calls = %d, want 1", calls.Load())
		}
		assertEntryCount(t, upload, 1)
	})
}
