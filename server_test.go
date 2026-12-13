package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const imagePath = "/upload/resize_cache/a/100_100/photo.png"

var imageBytes = testPNG(1)

func testPNG(width int) string {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, width, 1))); err != nil {
		panic(err)
	}
	return buf.String()
}

func requestImage(t *testing.T, method string, source http.HandlerFunc) (*httptest.ResponseRecorder, string) {
	t.Helper()
	return requestLimitedImage(t, method, source, 50<<20)
}
func requestLimitedImage(t *testing.T, method string, source http.HandlerFunc, limit int64) (*httptest.ResponseRecorder, string) {
	t.Helper()
	srv, upload := newTestServer(t, source, fmt.Sprintf("max_bytes: %d\n", limit))
	return serveTestRequest(srv.Handler, method, imagePath+"?w=100"), upload
}

func serveTestRequest(handler http.Handler, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://shop.local"+path, nil)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

func newTestServer(t *testing.T, source http.HandlerFunc, options string) (*http.Server, string) {
	t.Helper()
	return newTestSite(t, source, options, "")
}

func newTestSite(t *testing.T, source http.HandlerFunc, options, siteOptions string) (*http.Server, string) {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")
	upload := filepath.Join(dir, "upload")
	write(t, file, options+fmt.Sprintf("sites:\n  shop.local:\n    source: %s\n    upload: %s\n", "http://origin.local", upload)+siteOptions)
	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cfg.close)
	srv := newServer(cfg, localTransport(source))
	if srv.Addr != "127.0.0.1:8090" {
		t.Fatal(srv.Addr)
	}
	return srv, upload
}

func TestFirstGetReturnsAndStoresImage(t *testing.T) {
	res, upload := requestImage(t, "GET", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.RequestURI != imagePath {
			t.Errorf("unexpected source request %s %s", r.Method, r.RequestURI)
		}
		w.Header().Set("Content-Type", "image/png")
		fmt.Fprint(w, imageBytes)
	})
	if res.Code != 200 || res.Body.String() != imageBytes || res.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("response: %v", res)
	}
	data, err := os.ReadFile(filepath.Join(upload, "resize_cache/a/100_100/photo.png"))
	if err != nil || string(data) != imageBytes {
		t.Fatalf("copy: %q, %v", data, err)
	}
}

func TestHeadReturnsHeadersWithoutCopy(t *testing.T) {
	res, upload := requestImage(t, "HEAD", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "HEAD" || r.RequestURI != imagePath {
			t.Errorf("unexpected source request %s %s", r.Method, r.RequestURI)
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Content-Length", "128")
		w.Header().Set("ETag", `"v1"`)
	})
	if res.Code != 200 || res.Body.Len() != 0 || res.Header().Get("Content-Length") != "128" || res.Header().Get("ETag") != `"v1"` || res.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("response: %v", res)
	}
	assertNoUpload(t, upload)
}

func TestPostRejectedBeforeDownload(t *testing.T) {
	res, _ := requestImage(t, "POST", func(http.ResponseWriter, *http.Request) { t.Error("unexpected source request") })
	if res.Code != 405 || res.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("response: %v", res)
	}
}

func TestMissingOrInterruptedImageLeavesNoCopy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		source http.HandlerFunc
	}{
		{"missing", 404, http.NotFound},
		{"interrupted", 502, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "128")
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, imageBytes)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, upload := requestImage(t, "GET", tc.source)
			if res.Code != tc.status {
				t.Fatalf("status %d", res.Code)
			}
			assertNoUpload(t, upload)
		})
	}
}

type singleListener struct{ conn net.Conn }

func (l *singleListener) Accept() (net.Conn, error) {
	if l.conn == nil {
		return nil, net.ErrClosed
	}
	c := l.conn
	l.conn = nil
	return c, nil
}
func (*singleListener) Close() error   { return nil }
func (*singleListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestRejectGeneralOptions(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	srv := newServer(Config{}, nil)
	go srv.Serve(&singleListener{conn: server})
	if _, err := io.WriteString(client, "OPTIONS * HTTP/1.1\r\nHost: shop.local\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 405 {
		t.Fatal(resp.Status)
	}
}

func assertNoUpload(t *testing.T, upload string) {
	t.Helper()
	if _, err := os.Stat(upload); !os.IsNotExist(err) {
		t.Fatalf("unexpected upload directory, stat error %v", err)
	}
}

func TestInvalidImageLeavesNoCopy(t *testing.T) {
	for _, tc := range []struct{ name, typ, body string }{
		{"wrong MIME", "image/jpeg", imageBytes},
		{"HTML", "image/png", "<!doctype html><html></html>"},
		{"executable", "image/png", "MZ\x90\x00"},
		{"invalid PNG", "image/png", "\x89PNG\r\n\x1a\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, upload := requestImage(t, "GET", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.typ)
				io.WriteString(w, tc.body)
			})
			if res.Code != 502 {
				t.Errorf("status %d", res.Code)
			}
			assertNoUpload(t, upload)
			assertEntryCount(t, filepath.Dir(upload), 1)
		})
	}
}

func TestDownloadAcceptsExactLimitAndRejectsOneExtraByte(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, extra := range []string{"", "x"} {
			t.Run(fmt.Sprintf("stream=%t/extra=%d", stream, len(extra)), func(t *testing.T) {
				res, upload := requestLimitedImage(t, "GET", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "image/png")
					if stream {
						w.(http.Flusher).Flush()
					}
					io.WriteString(w, imageBytes+extra)
				}, int64(len(imageBytes)))
				if extra != "" {
					if res.Code != 413 {
						t.Errorf("status %d", res.Code)
					}
					assertNoUpload(t, upload)
					assertEntryCount(t, filepath.Dir(upload), 1)
				} else if res.Code != 200 || res.Body.String() != imageBytes {
					t.Errorf("unexpected response %d", res.Code)
				}
			})
		}
	}
}

func TestSVGRequiresSingleSVGRoot(t *testing.T) {
	matchesSVG := func(body string) bool { return matchesImage("svg", strings.NewReader(body), int64(len(body))) }
	if !matchesType("svg", "image/svg+xml; charset=utf-8") || !matchesSVG(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"><path/></svg>`) {
		t.Fatal("valid SVG rejected")
	}
	for _, body := range []string{"<html><svg/></html>", "<svg/><html/>", "<svg>", "MZ<svg/>"} {
		if matchesSVG(body) {
			t.Errorf("accepted %q", body)
		}
	}
}

func localTransport(source http.HandlerFunc) *http.Transport {
	return &http.Transport{DisableKeepAlives: true, DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr != "origin.local:80" {
			return nil, fmt.Errorf("unexpected source %s", addr)
		}
		client, server := net.Pipe()
		origin := &http.Server{Handler: source}
		go origin.Serve(&singleListener{conn: server})
		return client, nil
	}}
}
