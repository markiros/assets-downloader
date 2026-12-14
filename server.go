package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func sourceTransport(cfg Config) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: cfg.ConnectTimeout, KeepAlive: 30 * time.Second}).DialContext
	return tr
}

func newServer(cfg Config, transport http.RoundTripper) *http.Server {
	if transport == nil {
		transport = sourceTransport(cfg)
	}
	return httpServer(cfg.Listen, downloadHandler(cfg, transport, newMonitor(io.Discard)))
}

func downloadHandler(cfg Config, transport http.RoundTripper, m *monitor) http.Handler {
	return newDownloads(cfg).handler(cfg, transport, m, nil)
}

func (pool *downloads) handler(cfg Config, transport http.RoundTripper, m *monitor, generations map[string]uint64) http.Handler {
	logger := m.logger(cfg)
	clients := make(map[string]*http.Client)
	aliases := make(map[string]string)
	for name, site := range cfg.Sites {
		clients[name] = &http.Client{Transport: transport, CheckRedirect: site.checkRedirect}
		for _, alias := range site.Aliases {
			aliases[alias] = name
		}
	}
	load := func(r *http.Request, host string, site Site) (downloadResult, *os.File) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return downloadResult{status: http.StatusMethodNotAllowed}, nil
		}
		dir, name, ok := site.destination(r.URL.Path)
		if !ok {
			return downloadResult{status: http.StatusNotFound}, nil
		}
		ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
		if result, copy := openCopyResponse(dir, name, ext); copy != nil {
			return result, copy
		}
		target := strings.TrimRight(site.Source, "/") + r.URL.EscapedPath()
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, nil)
		if err != nil {
			return downloadResult{status: http.StatusBadGateway}, nil
		}
		req.Header.Set("Accept-Encoding", "identity")
		site.authorize(req)
		key := requestKey{
			resourceKey: resourceKey{host, generations[host], r.URL.Path},
			method:      r.Method,
			destination: filepath.Join(dir.anchor.Name(), dir.relative, name),
		}
		result := pool.run(r.Context(), key, site.Timeout, func(ctx context.Context) (loaded downloadResult) {
			if copy, _, err := dir.openCopy(name); err == nil {
				copy.Close()
				return downloadResult{status: http.StatusOK}
			}
			if r.Method == http.MethodGet {
				m.startDownload()
				defer func() { m.finishDownload(loaded) }()
			}
			return download(clients[host], req.WithContext(ctx), ext, dir, name, site.MaxBytes, cfg.Retries)
		})
		// Only a HEAD served by the source already has response headers.
		if result.status == http.StatusOK && result.header == nil {
			return openCopyResponse(dir, name, ext)
		}
		return result, nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" || r.URL.Path == "/stats" {
			m.probe(w, r, len(cfg.Sites))
			return
		}
		start := time.Now()
		host, _, _ := strings.Cut(r.Host, ":")
		host = strings.ToLower(host)
		if name, ok := aliases[host]; ok {
			host = name
		}
		site, known := cfg.Sites[host]
		if !known {
			host = "unknown"
		}
		log := logger.With("site", host, "path", r.URL.Path, "method", r.Method)
		log.Debug("request started")
		result, copy := load(r, host, site)
		if copy != nil {
			defer copy.Close()
			w.Header().Set("Content-Type", result.header.Get("Content-Type"))
			response := &resourceResponse{ResponseWriter: w}
			http.ServeContent(response, normalizeRange(r), "", result.modified, copy)
			result.status = response.status
			result.size = response.written
			m.record(r.Context(), log, start, result)
			return
		}
		m.record(r.Context(), log, start, result)
		if result.status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", "GET, HEAD")
		}
		if result.status != http.StatusOK {
			w.WriteHeader(result.status)
			return
		}
		copyHeaders(w, result.header)
		w.WriteHeader(http.StatusOK)
	})
}

func normalizeRange(r *http.Request) *http.Request {
	value := r.Header.Get("Range")
	if value == "" || r.Method == http.MethodGet && strings.HasPrefix(value, "bytes=") {
		return r
	}
	r = r.Clone(r.Context())
	unit, ranges, ok := strings.Cut(value, "=")
	if r.Method == http.MethodGet && ok && strings.EqualFold(unit, "bytes") {
		r.Header.Set("Range", "bytes="+ranges)
	} else {
		r.Header.Del("Range")
	}
	return r
}

type resourceResponse struct {
	written int64
	http.ResponseWriter
	status int
}

func (w *resourceResponse) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	return n, err
}

func (w *resourceResponse) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func openCopyResponse(dir storageRoot, name, ext string) (downloadResult, *os.File) {
	copy, info, err := dir.openCopy(name)
	if err != nil {
		return downloadResult{status: http.StatusInternalServerError}, nil
	}
	return downloadResult{
		status:   http.StatusOK,
		modified: info.ModTime(),
		header: http.Header{
			"Content-Type": {resourceTypes[ext]},
		},
	}, copy
}

func httpServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:                         addr,
		Handler:                      handler,
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            5 * time.Second,
	}
}

func (site Site) authorize(req *http.Request) {
	if site.Auth != nil {
		req.SetBasicAuth(site.username, site.password)
	}
}

func (site Site) checkRedirect(req *http.Request, via []*http.Request) error {
	const maxRedirects = 5
	target, origin := req.URL, via[0].URL
	if len(via) > maxRedirects || target.User != nil || (target.Scheme != "https" && target.Scheme != "http") {
		return http.ErrUseLastResponse
	}
	// net/http can copy credentials to subdomains and other ports.
	req.Header.Del("Authorization")
	req.Header.Del("Referer")
	if target.Scheme == origin.Scheme && strings.EqualFold(target.Host, origin.Host) {
		site.authorize(req)
		return nil
	}
	if !slices.Contains(site.AllowedRedirectHosts, strings.ToLower(target.Hostname())) {
		return http.ErrUseLastResponse
	}
	return nil
}

func (site Site) destination(p string) (storageRoot, string, bool) {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(p), "."))
	if !fs.ValidPath(strings.TrimPrefix(p, "/")) || strings.ContainsAny(p, "\\\x00") || resourceTypes[ext] == "" || !slices.Contains(site.Extensions, ext) {
		return storageRoot{}, "", false
	}
	for _, prefix := range site.Exclude {
		if strings.HasPrefix(p, prefix) {
			return storageRoot{}, "", false
		}
	}
	var section string
	for prefix := range site.Paths {
		if len(prefix) > len(section) && strings.HasPrefix(p, prefix) {
			section = prefix
		}
	}
	return site.roots[section], strings.TrimPrefix(p, section), section != ""
}

func copyHeaders(w http.ResponseWriter, header http.Header) {
	for _, key := range []string{"Content-Type", "Content-Length", "ETag", "Last-Modified", "Cache-Control", "Content-Encoding", "Content-Disposition"} {
		if value := header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
}

type downloadResult struct {
	status   int
	header   http.Header
	size     int64
	modified time.Time
}

func download(client *http.Client, req *http.Request, ext string, dir storageRoot, name string, maxBytes int64, retries int) downloadResult {
	ctx := req.Context()
	for attempt := 0; ; attempt++ {
		result, err := fetchResource(client, req, ext, dir, name, maxBytes)
		if err == nil {
			return result
		}
		if ctx.Err() != nil || attempt >= retries {
			var networkError net.Error
			if ctx.Err() == context.DeadlineExceeded || errors.As(err, &networkError) && networkError.Timeout() {
				return downloadResult{status: http.StatusGatewayTimeout}
			}
			return downloadResult{status: http.StatusBadGateway}
		}
	}
}

// Only transport and body read failures are eligible for another attempt.
func fetchResource(client *http.Client, req *http.Request, ext string, dir storageRoot, name string, limit int64) (downloadResult, error) {
	resp, err := client.Do(req)
	if err != nil {
		return downloadResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return downloadResult{status: http.StatusNotFound}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return downloadResult{status: http.StatusBadGateway}, nil
	}
	if resp.ContentLength > limit {
		return downloadResult{status: http.StatusRequestEntityTooLarge}, nil
	}
	if !matchesType(ext, resp.Header.Get("Content-Type")) {
		return downloadResult{status: http.StatusBadGateway}, nil
	}
	if req.Method == http.MethodHead {
		return downloadResult{status: http.StatusOK, header: resp.Header}, nil
	}
	stage, err := dir.stageCopy()
	if err != nil {
		return downloadResult{status: http.StatusInternalServerError}, nil
	}
	defer stage.discard()
	writer := downloadWriter{file: stage.file}
	size, err := io.Copy(&writer, io.LimitReader(resp.Body, limit))
	if writer.err != nil {
		return downloadResult{status: http.StatusInternalServerError}, nil
	}
	if err != nil {
		return downloadResult{}, err
	}
	if size == limit {
		var extra [1]byte
		if n, err := io.ReadFull(resp.Body, extra[:]); n > 0 {
			return downloadResult{status: http.StatusRequestEntityTooLarge}, nil
		} else if err != io.EOF {
			return downloadResult{}, err
		}
	}
	ctx := req.Context()
	valid := matchesResource(ctx, ext, io.NewSectionReader(stage.file, 0, size))
	if err := ctx.Err(); err != nil {
		return downloadResult{}, err
	}
	if !valid {
		return downloadResult{status: http.StatusBadGateway}, nil
	}
	modified, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
	if err := dir.publishCopy(ctx, &stage, name, size, modified); err != nil {
		if err := ctx.Err(); err != nil {
			return downloadResult{}, err
		}
		return downloadResult{status: http.StatusInternalServerError}, nil
	}
	return downloadResult{status: http.StatusOK, size: size}, nil
}

type downloadWriter struct {
	file *os.File
	err  error
}

func (w *downloadWriter) Write(data []byte) (int, error) {
	n, err := w.file.Write(data)
	w.err = err
	return n, err
}

type downloadReader struct {
	context.Context
	io.Reader
}

func (r downloadReader) Read(data []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(data)
}

type downloadReaderAt struct {
	context.Context
	io.ReaderAt
}

func (r downloadReaderAt) ReadAt(data []byte, offset int64) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.ReaderAt.ReadAt(data, offset)
}
