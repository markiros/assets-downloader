package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestMaxBytesAcceptsUnitsAndRejectsInvalidSizes(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int64
	}{
		{"1024", 1024},
		{"1KB", 1000},
		{"2 MB", 2_000_000},
		{"3GB", 3_000_000_000},
		{"1KiB", 1 << 10},
		{"'2 MiB'", 2 << 20},
		{"3GiB", 3 << 30},
		{"9223372036854775807", 1<<63 - 1},
		{"9223372036854775808", 0},
		{"8589934592GiB", 0},
		{"0", 0},
		{"0MB", 0},
		{"-1", 0},
		{"1.5", 0},
		{"1.5MB", 0},
		{"1TB", 0},
		{"null", 0},
		{"true", 0},
		{"[1]", 0},
	} {
		t.Run(tc.value, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "config.yaml")
			upload := t.TempDir()
			for _, location := range []string{"global", "site"} {
				t.Run(location, func(t *testing.T) {
					settings := fmt.Sprintf("sites:\n  a.local:\n    source: http://origin.local\n    upload: %s\n", upload)
					if location == "global" {
						settings = "max_bytes: " + tc.value + "\n" + settings
					} else {
						settings += "    max_bytes: " + tc.value + "\n"
					}
					write(t, file, settings)
					cfg, err := loadConfig(file)
					if err != nil {
						if tc.want != 0 {
							t.Fatal(err)
						}
						return
					}
					defer cfg.close()
					if tc.want == 0 {
						t.Fatal("accepted invalid max_bytes")
					}
					got := cfg.MaxBytes
					if location == "site" {
						got = cfg.Sites["a.local"].MaxBytes
					}
					if got != tc.want {
						t.Fatalf("max_bytes = %d, want %d", got, tc.want)
					}
				})
			}
		})
	}
}

func TestSitesInheritDownloadLimitsIndependently(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	file := siteConfig(t, a, b)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, global := range []struct {
		yaml     string
		maxBytes int64
		timeout  time.Duration
	}{
		{"", 50 << 20, 30 * time.Second},
		{"max_bytes: 2MiB\ntimeout: 12s\n", 2 << 20, 12 * time.Second},
	} {
		settings := strings.Replace(string(data), "  a.local:\n", "  a.local:\n    max_bytes: 1KB\n", 1)
		write(t, file, global.yaml+settings+"    timeout: 2s\n")
		cfg, err := loadConfig(file)
		if err != nil {
			t.Fatal(err)
		}
		siteA, siteB := cfg.Sites["a.local"], cfg.Sites["b.local"]
		cfg.close()
		if siteA.MaxBytes != 1000 || siteA.Timeout != global.timeout ||
			siteB.MaxBytes != global.maxBytes || siteB.Timeout != 2*time.Second {
			t.Errorf("site a limits (%d, %s), site b limits (%d, %s)", siteA.MaxBytes, siteA.Timeout, siteB.MaxBytes, siteB.Timeout)
		}
	}
	write(t, file, string(data)+"    timeout: 0s\n")
	if cfg, err := loadConfig(file); err == nil {
		cfg.close()
		t.Fatal("accepted zero site timeout")
	}
}

func TestSiteSizeLimitAcceptsExactSizeAndRejectsLargerResponses(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	file := siteConfig(t, a, b)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, file, fmt.Sprintf("max_bytes: %d\n%s", len(imageBytes)+1,
		strings.Replace(string(data), "  a.local:\n", fmt.Sprintf("  a.local:\n    max_bytes: %d\n", len(imageBytes)), 1)))
	h := siteHandler(t, file, func(w http.ResponseWriter, r *http.Request) {
		body := imageBytes
		if !strings.HasSuffix(r.URL.Path, "/exact.png") {
			body += "x"
		}
		w.Header().Set("Content-Type", "image/png")
		if strings.HasSuffix(r.URL.Path, "/chunked.png") {
			w.(http.Flusher).Flush()
		} else {
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		}
		io.WriteString(w, body)
	})
	for _, tc := range []struct {
		host, name, dir string
		status          int
		body            string
	}{
		{"a.local", "exact.png", a, 200, imageBytes},
		{"a.local", "declared.png", a, 413, ""},
		{"a.local", "chunked.png", a, 413, ""},
		{"b.local", "declared.png", b, 200, imageBytes + "x"},
		{"b.local", "chunked.png", b, 200, imageBytes + "x"},
	} {
		if code := siteGet(h, tc.host+"/upload/"+tc.name); code != tc.status {
			t.Errorf("%s/%s: status = %d, want %d", tc.host, tc.name, code, tc.status)
		}
		copy, err := os.ReadFile(filepath.Join(tc.dir, tc.name))
		if tc.status == 200 && (err != nil || string(copy) != tc.body) ||
			tc.status == 413 && !os.IsNotExist(err) {
			t.Errorf("%s/%s: unexpected copy, read error = %v", tc.host, tc.name, err)
		}
	}
	assertEntryCount(t, a, 1)
	assertEntryCount(t, b, 2)
}

func TestSiteTimeoutIncludesQueueAndBothAttempts(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	file := siteConfig(t, a, b)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, file, "concurrency: 1\ntimeout: 30s\n"+string(data)+"    timeout: 10s\n")
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		h := siteHandler(t, file, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/a/upload/hold.png":
				time.Sleep(4 * time.Second)
				serveImage(w, r)
			case "/b/upload/retry.png":
				if attempts.Add(1) == 1 {
					time.Sleep(4 * time.Second)
					w.Header().Set("Content-Type", "image/png")
					w.Header().Set("Content-Length", fmt.Sprint(len(imageBytes)))
					io.WriteString(w, "partial")
					return
				}
				<-r.Context().Done()
			}
		})
		first := make(chan int, 1)
		go func() { first <- siteGet(h, "a.local/upload/hold.png") }()
		synctest.Wait()
		start := time.Now()
		code := siteGet(h, "b.local/upload/retry.png")
		if elapsed := time.Since(start); code != 504 || elapsed != 10*time.Second || attempts.Load() != 2 {
			t.Errorf("status = %d, elapsed = %s, attempts = %d", code, elapsed, attempts.Load())
		}
		if code := <-first; code != 200 {
			t.Errorf("neighbor status = %d, want 200", code)
		}
		assertEntryCount(t, b, 0)
	})
}
