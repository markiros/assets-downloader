package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func fakeManagers(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("PATH", home)
	t.Setenv("FAIL_ACTION", "")
	for _, name := range []string{"launchctl", "systemctl"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(`#!/bin/sh
echo "${0##*/} $*" >> "$HOME/calls"
if [ -n "$FAIL_ACTION" ]; then echo "manager failed" >&2; exit 42; fi
if [ "$1" = print ]; then echo "PASSWORD => SECRET"; fi
echo 'state = running'
`), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func TestServiceCLIForwardsManagerFailureWithoutLoadingConfig(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip()
	}
	fakeManagers(t)
	t.Setenv("FAIL_ACTION", "1")
	msg := invoke(t, false, "service", "status")
	if !strings.Contains(msg, "manager failed") || !strings.Contains(msg, "42") {
		t.Fatal(msg)
	}
	invoke(t, false, "service", "unknown")
	invoke(t, false, "service")
}

func TestServiceLifecycleUsesUserManagerAndPreservesFilesOnFailure(t *testing.T) {
	for _, platform := range []string{"linux", "darwin"} {
		t.Run(platform, func(t *testing.T) {
			home := fakeManagers(t)
			config := filepath.Join(home, "shop & media %u $USER.yaml")
			file := filepath.Join(home, ".config/systemd/user/assets-downloader.service")
			commands := []string{
				"systemctl --user enable assets-downloader.service",
				"systemctl --user start assets-downloader.service",
				"systemctl --user start assets-downloader.service",
				"systemctl --user stop assets-downloader.service",
				"systemctl --user restart assets-downloader.service",
				"systemctl --user status --no-pager --lines=0 assets-downloader.service",
				"systemctl --user disable --now assets-downloader.service",
				"systemctl --user daemon-reload",
			}
			want := "shop & media %%u $$USER.yaml"
			if platform == "darwin" {
				file = filepath.Join(home, "Library/LaunchAgents/local.assets-downloader.plist")
				domain := fmt.Sprintf("gui/%d", os.Getuid())
				target := domain + "/local.assets-downloader"
				commands = []string{
					"launchctl bootstrap " + domain + " " + file,
					"launchctl kickstart " + target,
					"launchctl kill SIGTERM " + target,
					"launchctl kickstart -k " + target,
					"launchctl print " + target,
					"launchctl bootout " + target,
				}
				want = "shop &amp; media %u $USER.yaml"
			}
			var output bytes.Buffer
			action := func(name string) error { return manageService(platform, name, config, &output) }
			if err := action("install"); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(file)
			if err != nil || !strings.Contains(string(data), want) || !strings.Contains(string(data), "serve") {
				t.Fatalf("%v %s", err, data)
			}
			if err := action("install"); !errors.Is(err, os.ErrExist) {
				t.Fatalf("reinstall: %v", err)
			}
			for _, name := range []string{"start", "stop", "restart", "status"} {
				output.Reset()
				if err := action(name); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.Contains(output.String(), "running") || strings.Contains(output.String(), "SECRET") {
				t.Fatal(output.String())
			}
			if err := action("uninstall"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("definition not removed")
			}
			got, err := os.ReadFile(filepath.Join(home, "calls"))
			if err != nil || string(got) != strings.Join(commands, "\n")+"\n" {
				t.Fatalf("commands %v %s", err, got)
			}
			if err := action("install"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAIL_ACTION", "1")
			if err := action("uninstall"); err == nil {
				t.Fatal("expected manager failure")
			}
			if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, data) {
				t.Fatal("lost service definition")
			}
			write(t, file, "custom")
			t.Setenv("FAIL_ACTION", "")
			if err := action("uninstall"); err == nil {
				t.Fatal("removed foreign description")
			}
		})
	}
}

func TestServiceExamplesMatchGeneratedFiles(t *testing.T) {
	for _, tc := range []struct{ platform, home, name string }{
		{"linux", "/home/alex", "assets-downloader.service"},
		{"darwin", "/Users/alex", "local.assets-downloader.plist"},
	} {
		data, err := os.ReadFile(filepath.Join("tests/fixtures", tc.name))
		if err != nil {
			t.Fatal(err)
		}
		got := serviceDefinition(tc.platform, tc.home+"/.local/bin/assets-downloader", tc.home+"/.config/assets-downloader/config.yaml")
		if string(data) != got {
			t.Errorf("%s differs from generated file", tc.name)
		}
	}
}

func TestServiceInstallRemovesNewDefinitionWhenRegistrationFails(t *testing.T) {
	for _, platform := range []string{"darwin", "linux"} {
		t.Run(platform, func(t *testing.T) {
			home := fakeManagers(t)
			t.Setenv("FAIL_ACTION", "1")
			file := filepath.Join(home, "config.yaml")
			var buf bytes.Buffer
			if err := manageService(platform, "install", file, &buf); err == nil || !strings.Contains(err.Error(), "manager failed") {
				t.Fatalf("install: %v", err)
			}
			t.Setenv("FAIL_ACTION", "")
			if err := manageService(platform, "install", file, &buf); err != nil {
				t.Fatalf("retry: %v", err)
			}
		})
	}
}
