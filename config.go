package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	files          []configFile
	Listen         string
	Sites          map[string]Site
	ConnectTimeout time.Duration `yaml:"connect_timeout"`
	downloadLimits `yaml:",inline"`
	Concurrency    int
	Retries        int
	NotFoundTTL    time.Duration `yaml:"not_found_ttl"`
	LogLevel       string        `yaml:"log_level"`
	LogFormat      string        `yaml:"log_format"`
}
type Site struct {
	downloadLimits       `yaml:",inline"`
	username, password   string
	roots                map[string]storageRoot
	Source               string
	Aliases              []string
	Upload               string
	Paths                map[string]string
	Exclude              []string
	Extensions           []string
	AllowedRedirectHosts []string `yaml:"allowed_redirect_hosts"`
	Auth                 *struct{ Username, Password string }
}

type downloadLimits struct {
	// A node distinguishes an omitted size from null and avoids YAML's rounding of floats.
	MaxBytesValue yaml.Node      `yaml:"max_bytes"`
	TimeoutValue  *time.Duration `yaml:"timeout"`
	MaxBytes      int64          `yaml:"-"`
	Timeout       time.Duration  `yaml:"-"`
}

func (limits *downloadLimits) resolve(defaults downloadLimits) error {
	resolved := downloadLimits{MaxBytes: defaults.MaxBytes, Timeout: defaults.Timeout}
	if !limits.MaxBytesValue.IsZero() {
		size, err := parseMaxBytes(&limits.MaxBytesValue)
		if err != nil {
			return err
		}
		resolved.MaxBytes = size
	}
	if limits.TimeoutValue != nil {
		if *limits.TimeoutValue <= 0 {
			return errors.New("invalid timeout")
		}
		resolved.Timeout = *limits.TimeoutValue
	}
	*limits = resolved
	return nil
}

var sizeWithUnit = regexp.MustCompile(`^([0-9]+)[ \t]*([A-Za-z]*)$`)
var sizeMultipliers = map[string]int64{
	"": 1, "KB": 1000, "MB": 1000 * 1000, "GB": 1000 * 1000 * 1000,
	"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30,
}

func parseMaxBytes(value *yaml.Node) (int64, error) {
	var size int64
	switch value.ShortTag() {
	case "!!int":
		if err := value.Decode(&size); err == nil && size > 0 {
			return size, nil
		}
	case "!!str":
		var text string
		if err := value.Decode(&text); err == nil {
			parts := sizeWithUnit.FindStringSubmatch(strings.TrimSpace(text))
			if parts != nil {
				multiplier := sizeMultipliers[parts[2]]
				size, err := strconv.ParseInt(parts[1], 10, 64)
				if err == nil && size > 0 && multiplier > 0 && size <= math.MaxInt64/multiplier {
					return size * multiplier, nil
				}
			}
		}
	}
	return 0, errors.New("invalid max_bytes")
}

type configFile struct{ name, data string }

func readConfigFiles(file string) ([]configFile, error) {
	names := []string{file}
	dir := filepath.Join(filepath.Dir(file), "sites.d")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		ext := filepath.Ext(entry.Name())
		if entry.IsDir() || (ext != ".yaml" && ext != ".yml") {
			continue
		}

		names = append(names, filepath.Join(dir, entry.Name()))
	}
	files := make([]configFile, 0, len(names))
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		files = append(files, configFile{name, string(data)})
	}
	return files, nil
}

func decodeFile[T any](input configFile, target *T) error {
	file := input.name
	dec := yaml.NewDecoder(strings.NewReader(input.data))
	dec.KnownFields(true)
	// YAML type errors may quote secret values.
	if err := dec.Decode(&target); err != nil || target == nil {
		return fmt.Errorf("%s: invalid YAML or unknown configuration field", file)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("%s: expected one YAML document", file)
	}
	return nil
}

func loadConfig(file string) (Config, error) {
	files, err := readConfigFiles(file)
	if err != nil {
		return Config{}, err
	}
	return parseConfig(files)
}

func parseConfig(files []configFile) (Config, error) {
	cfg := Config{files: files, Listen: "127.0.0.1:8090", Sites: map[string]Site{}, ConnectTimeout: 5 * time.Second, Concurrency: 10, Retries: 1, NotFoundTTL: 5 * time.Minute, LogLevel: "info", LogFormat: "text"}
	if err := decodeFile(files[0], &cfg); err != nil {
		return Config{}, err
	}
	addr, err := netip.ParseAddrPort(cfg.Listen)
	if err != nil || addr.Port() == 0 || cfg.Sites == nil {
		return Config{}, errors.New("expected listen IP:port and a sites mapping")
	}
	if err := cfg.downloadLimits.resolve(downloadLimits{MaxBytes: 50 << 20, Timeout: 30 * time.Second}); err != nil {
		return Config{}, err
	}
	if cfg.ConnectTimeout <= 0 || cfg.Concurrency <= 0 || cfg.Retries < 0 || cfg.NotFoundTTL < 0 {
		return Config{}, errors.New("invalid download limits")
	}
	switch cfg.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return Config{}, errors.New("invalid log_level")
	}
	if cfg.LogFormat != "text" && cfg.LogFormat != "json" {
		return Config{}, errors.New("invalid log_format")
	}
	for _, partFile := range files[1:] {
		var part struct{ Sites map[string]Site }
		name := partFile.name
		if err := decodeFile(partFile, &part); err != nil {
			return Config{}, err
		}
		if part.Sites == nil {
			return Config{}, fmt.Errorf("%s: missing sites mapping", name)
		}
		for host, site := range part.Sites {
			if _, ok := cfg.Sites[host]; ok {
				return Config{}, fmt.Errorf("%s: duplicate site %s", name, host)
			}
			cfg.Sites[host] = site
		}
	}
	seen := map[string]bool{}
	for name, site := range cfg.Sites {
		for _, host := range append([]string{name}, site.Aliases...) {
			if !validHost(host) || seen[host] {
				return Config{}, fmt.Errorf("invalid or duplicate host %q", host)
			}
			seen[host] = true
		}
		if err := site.validate(); err != nil {
			return Config{}, fmt.Errorf("site %s: %w", name, err)
		}
		if err := site.downloadLimits.resolve(cfg.downloadLimits); err != nil {
			return Config{}, fmt.Errorf("site %s: %w", name, err)
		}
		cfg.Sites[name] = site
	}
	for host, site := range cfg.Sites {
		site.roots = make(map[string]storageRoot)
		cfg.Sites[host] = site
		for prefix, dir := range site.Paths {
			root, err := openStorage(dir)
			if err != nil {
				cfg.close()
				return Config{}, fmt.Errorf("site %s: %w", host, err)
			}
			site.roots[prefix] = root
		}
	}
	return cfg, nil
}

var label = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
var extension = regexp.MustCompile("^[a-z0-9]+$")
var envRef = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)

func validHost(host string) bool {
	if len(host) > 253 {
		return false
	}
	for _, part := range strings.Split(host, ".") {
		if !label.MatchString(part) {
			return false
		}
	}
	return true
}
func validPrefix(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p)+"/" == p && !strings.ContainsAny(p, "?#\\\x00")
}

func (s *Site) validate() error {
	u, err := url.Parse(s.Source)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || strings.Contains(s.Source, "#") || u.ForceQuery {
		return errors.New("expected HTTP(S) source without credentials, query or fragment")
	}
	if s.Upload != "" {
		if len(s.Paths) > 0 {
			return errors.New("choose either upload or paths")
		}
		s.Paths = map[string]string{"/upload/": s.Upload}
	}
	if len(s.Paths) == 0 {
		return errors.New("missing upload or paths")
	}
	for prefix, dir := range s.Paths {
		if !validPrefix(prefix) || !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
			return errors.New("expected /section/ and absolute destination directory")
		}
	}
	for _, p := range s.Exclude {
		if !validPrefix(p) {
			return errors.New("invalid exclude prefix")
		}
	}
	for _, h := range s.AllowedRedirectHosts {
		if !validHost(h) {
			return errors.New("invalid redirect host")
		}
	}
	if s.Extensions == nil {
		s.Extensions = []string{"jpg", "jpeg", "png", "gif", "webp", "avif", "svg", "ico"}
	}
	for _, ext := range s.Extensions {
		if !extension.MatchString(ext) {
			return errors.New("invalid extension")
		}
	}
	if s.Auth != nil {
		s.username = authValue(s.Auth.Username)
		s.password = authValue(s.Auth.Password)
		if s.username == "" || s.password == "" {
			return errors.New("auth requires populated environment variable references")
		}
	}
	return nil
}

func authValue(ref string) string {
	match := envRef.FindStringSubmatch(ref)
	if match == nil {
		return ""
	}
	return os.Getenv(match[1])
}
