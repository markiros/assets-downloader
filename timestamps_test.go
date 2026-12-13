package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGETPreservesSourceModificationTimeOnPublishedCopy(t *testing.T) {
	modified := time.Date(2022, time.March, 4, 5, 6, 7, 0, time.UTC)
	for _, tc := range []struct {
		name          string
		createSection bool
	}{
		{"existing section", true},
		{"new section", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sourceCalls int
			srv, upload := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
				sourceCalls++
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("Last-Modified", modified.Format(http.TimeFormat))
				fmt.Fprint(w, imageBytes)
			}, "")
			if tc.createSection {
				if err := os.Mkdir(upload, 0755); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				res := serveTestRequest(srv.Handler, http.MethodGet, imagePath)
				if res.Code != http.StatusOK || res.Body.String() != imageBytes {
					t.Fatalf("GET: got status %d and %d bytes", res.Code, res.Body.Len())
				}
				if got := res.Header().Get("Last-Modified"); got != modified.Format(http.TimeFormat) {
					t.Errorf("GET Last-Modified = %q", got)
				}
			}
			info, err := os.Stat(filepath.Join(upload, strings.TrimPrefix(imagePath, "/upload/")))
			if err != nil {
				t.Fatal(err)
			}
			if !info.ModTime().Equal(modified) || sourceCalls != 1 {
				t.Fatalf("copy mtime = %v, source calls = %d", info.ModTime(), sourceCalls)
			}
		})
	}
}

func TestGETUsesLocalModificationTimeWhenSourceDateIsUnavailable(t *testing.T) {
	for _, header := range []string{"", "invalid date"} {
		t.Run(header, func(t *testing.T) {
			srv, upload := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "image/png")
				if header != "" {
					w.Header().Set("Last-Modified", header)
				}
				fmt.Fprint(w, imageBytes)
			}, "")
			started := time.Now().Truncate(time.Second)
			res := serveTestRequest(srv.Handler, http.MethodGet, "/upload/file.png")
			if res.Code != http.StatusOK {
				t.Fatalf("GET: got status %d, want 200", res.Code)
			}
			info, err := os.Stat(filepath.Join(upload, "file.png"))
			if err != nil {
				t.Fatal(err)
			}
			got := info.ModTime()
			if got.Before(started) || got.After(time.Now()) || res.Header().Get("Last-Modified") != got.UTC().Format(http.TimeFormat) {
				t.Fatalf("copy mtime = %v, GET Last-Modified = %q", got, res.Header().Get("Last-Modified"))
			}
		})
	}
}
