package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

var version = "dev"

const usage = "Usage: assets-downloader <init|validate|sites|serve|version> [--config FILE] or assets-downloader nginx DOMAIN [--config FILE] or assets-downloader service <install|start|stop|restart|status|uninstall> [--config FILE]"

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errOut io.Writer) int {
	if err := execute(args, out, errOut); err != nil {
		fmt.Fprintln(errOut, "Error:", err)
		return 1
	}
	return 0
}

func execute(args []string, out, errOut io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "--help", "-h", "help":
		fmt.Fprintln(out, usage)
		return nil
	case "version":
		if len(args) != 1 {
			return errors.New(usage)
		}
		fmt.Fprintln(out, "assets-downloader", version)
		return nil
	case "init", "validate", "sites", "serve", "nginx", "service":
	default:
		return errors.New(usage)
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	file := flags.String("config", "", "YAML configuration file")
	params := args[1:]
	wantArgs := 0
	if args[0] == "nginx" || args[0] == "service" {
		wantArgs = 1
		if len(params) > 0 && !strings.HasPrefix(params[0], "-") {
			params = append(slices.Clone(params[1:]), params[0])
		}
	}
	if err := flags.Parse(params); err != nil || flags.NArg() != wantArgs {
		return errors.New(usage)
	}
	if *file == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		*file = filepath.Join(home, ".config", "assets-downloader", "config.yaml")
	}
	if args[0] == "service" {
		return manageService(runtime.GOOS, flags.Arg(0), *file, out)
	}
	if args[0] == "init" {
		if err := initialize(*file); err != nil {
			return err
		}
		fmt.Fprintln(out, "Created", *file)
		return nil
	}
	cfg, err := loadConfig(*file)
	if err != nil {
		return err
	}
	if args[0] == "serve" {
		ln, err := net.Listen("tcp", cfg.Listen)
		if err != nil {
			cfg.close()
			return err
		}
		return serveConfig(context.Background(), *file, cfg, ln, errOut, time.Second)
	}
	defer cfg.close()
	cfg.sharedWarnings(func(msg string) { fmt.Fprintln(errOut, "Warning:", msg) })
	if args[0] == "nginx" {
		return writeNginx(out, cfg, flags.Arg(0))
	}
	if args[0] == "validate" {
		fmt.Fprintf(out, "Configuration valid. Sites: %d\n", len(cfg.Sites))
		return nil
	}
	var names []string
	for name := range cfg.Sites {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintln(out, name)
	}
	return nil
}

func (cfg Config) sharedWarnings(warn func(string)) {
	owners := make(map[string]string)
	for name, site := range cfg.Sites {
		for _, root := range site.roots {
			dir := filepath.Join(root.anchor.Name(), root.relative)
			owner, seen := owners[dir]
			if !seen {
				owners[dir] = name
			} else if cfg.Sites[owner].Source != site.Source {
				warn(fmt.Sprintf("%s and %s share %q with different sources. The first published copy wins.", owner, name, dir))
			}
		}
	}
}

const example = `listen: "127.0.0.1:8090"
sites: {}
# Replace the empty mapping above with:
# sites:
#   example.dev.local:
#     source: https://example.org
#     paths:
#       /upload/: /absolute/path/to/upload
`

func initialize(file string) error {
	if err := os.MkdirAll(filepath.Join(filepath.Dir(file), "sites.d"), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(example)
	return errors.Join(err, f.Close())
}
