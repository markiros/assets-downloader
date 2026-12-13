package main

import (
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

func newServer(cfg Config, transport http.RoundTripper) *http.Server {
	client := &http.Client{Transport: transport, Timeout: cfg.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		host, _, _ := strings.Cut(r.Host, ":")
		site := cfg.Sites[strings.ToLower(host)]
		dir, name, ok := site.destination(r.URL.Path)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		target := strings.TrimRight(site.Source, "/") + r.URL.EscapedPath()
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, nil)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := client.Do(req)
		if err != nil {
			var networkError net.Error
			if errors.As(err, &networkError) && networkError.Timeout() {
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode == 404 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if resp.StatusCode != 200 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.Method == http.MethodHead {
			copyHeaders(w, resp)
			w.WriteHeader(http.StatusOK)
			return
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, cfg.MaxBytes))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if int64(len(data)) == cfg.MaxBytes {
			var extra [1]byte
			if _, err := io.ReadFull(resp.Body, extra[:]); err != io.EOF {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
		}
		if err := saveCopy(dir, name, data); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		copyHeaders(w, resp)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Write(data)
	})
	return &http.Server{
		Addr:                         cfg.Listen,
		Handler:                      handler,
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            5 * time.Second,
	}
}

func (site Site) destination(p string) (string, string, bool) {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(p), "."))
	if !fs.ValidPath(strings.TrimPrefix(p, "/")) || strings.ContainsAny(p, "\\\x00") || !slices.Contains(site.Extensions, ext) {
		return "", "", false
	}
	for _, prefix := range site.Exclude {
		if strings.HasPrefix(p, prefix) {
			return "", "", false
		}
	}
	var section string
	for prefix := range site.Paths {
		if len(prefix) > len(section) && strings.HasPrefix(p, prefix) {
			section = prefix
		}
	}
	return site.Paths[section], strings.TrimPrefix(p, section), section != ""
}

func saveCopy(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
		return err
	}
	tmp := path.Join(path.Dir(name), ".download-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	err = root.Link(tmp, name)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}

func copyHeaders(w http.ResponseWriter, resp *http.Response) {
	for _, key := range []string{"Content-Type", "Content-Length", "ETag", "Last-Modified", "Cache-Control", "Content-Encoding", "Content-Disposition"} {
		if value := resp.Header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
}
