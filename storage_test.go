package main

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	"testing"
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
	for _, p := range []string{"escape/a/test.png", "file.png"} {
		if res := getResource(h, p); res.Code != 500 {
			t.Errorf("%s: status %d", p, res.Code)
		}
	}
	assertEntryCount(t, other, 0)
	assertEntryCount(t, dir, 2)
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
	results := make(chan int, 2)
	for _, body := range []string{first, second} {
		h := storageHandler(t, dir, func(w http.ResponseWriter, _ *http.Request) {
			ready <- struct{}{}
			<-release
			fmt.Fprint(w, body)
		})
		go func() { results <- getResource(h, "cache/file.png").Code }()
	}
	<-ready
	<-ready
	close(release)
	for range 2 {
		if status := <-results; status != 200 {
			t.Errorf("status %d", status)
		}
	}
	cache := filepath.Join(dir, "cache")
	data, err := os.ReadFile(filepath.Join(cache, "file.png"))
	if err != nil || (string(data) != first && string(data) != second) {
		t.Fatalf("incomplete copy (%d bytes): %v", len(data), err)
	}
	assertEntryCount(t, cache, 1)
	assertEntryCount(t, dir, 1)
}

func TestExistingCopySurvivesDownload(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file.png")
	write(t, file, "original")
	h := storageHandler(t, dir, serveImage)
	if res := getResource(h, "file.png"); res.Code != 200 {
		t.Fatal(res.Code)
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
