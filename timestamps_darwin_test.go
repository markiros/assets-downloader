package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestGETKeepsLocalBirthTimeWhenSourceOnlyProvidesModificationTime(t *testing.T) {
	modified := time.Date(2022, time.March, 4, 5, 6, 7, 0, time.UTC)
	srv, upload := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Last-Modified", modified.Format(http.TimeFormat))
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
	birth := info.Sys().(*syscall.Stat_t).Birthtimespec
	created := time.Unix(birth.Sec, birth.Nsec)
	if created.Before(started) || created.After(time.Now()) || !info.ModTime().Equal(modified) {
		t.Fatalf("local copy creation time = %v, modification time = %v", created, info.ModTime())
	}
}
