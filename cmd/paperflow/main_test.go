package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantArgs []string
		check    func(*options) bool
	}{
		{"command only", []string{"watch"}, []string{"watch"}, nil},
		{"flags before command", []string{"--no-notify", "--watch", "/w", "watch"}, []string{"watch"},
			func(o *options) bool { return o.overrides.NoNotify && o.overrides.WatchDir == "/w" }},
		{"flags after command", []string{"watch", "--dry-run", "--ingest", "api"}, []string{"watch"},
			func(o *options) bool { return o.overrides.DryRun && o.overrides.Ingest == "api" }},
		{"equals syntax", []string{"--settle-delay=5s", "watch"}, []string{"watch"},
			func(o *options) bool { return o.overrides.SettleDelay == "5s" }},
		{"subcommand", []string{"--config", "/c.toml", "service", "install"}, []string{"service", "install"},
			func(o *options) bool { return o.configPath == "/c.toml" }},
		{"long version flag", []string{"--version"}, nil,
			func(o *options) bool { return o.showVersion }},
		{"short version flag", []string{"-v"}, nil,
			func(o *options) bool { return o.showVersion }},
		{"default config path", []string{"watch"}, []string{"watch"},
			func(o *options) bool {
				return strings.HasSuffix(o.configPath, filepath.Join("paperflow", "config.toml"))
			}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts, args, err := parseArgs(tt.args)
			if err != nil {
				t.Fatalf("parseArgs: %v", err)
			}
			if strings.Join(args, " ") != strings.Join(tt.wantArgs, " ") {
				t.Errorf("args = %q, want %q", args, tt.wantArgs)
			}
			if tt.check != nil && !tt.check(opts) {
				t.Errorf("unexpected options: %+v", opts)
			}
		})
	}
}

func TestParseArgsHelp(t *testing.T) {
	for _, arg := range []string{"--help", "-h"} {
		if _, _, err := parseArgs([]string{arg}); !errors.Is(err, flag.ErrHelp) {
			t.Errorf("parseArgs(%s) error = %v, want flag.ErrHelp", arg, err)
		}
	}
}

func TestParseArgsRejectsUnknownFlag(t *testing.T) {
	if _, _, err := parseArgs([]string{"--wacth", "/w", "watch"}); err == nil {
		t.Error("parseArgs should reject unknown flags")
	}
}

func TestPrintUsageListsFlags(t *testing.T) {
	opts, _, err := parseArgs(nil)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	printUsage(&b, opts.flags)

	for _, want := range []string{"--watch <dir>", "--paperless-token-file <file>", "--dry-run", "service install"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("usage should mention %q:\n%s", want, b.String())
		}
	}
	if strings.Contains(b.String(), "  --v ") {
		t.Error("usage should not list the -v alias")
	}
}

func TestTomlList(t *testing.T) {
	if got := tomlList([]string{"pdf", "~$*"}); got != `["pdf", "~$*"]` {
		t.Errorf("tomlList = %s", got)
	}
}

func TestOpenLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "paperflow.log")
	for _, line := range []string{"first\n", "second\n"} {
		file, err := openLog(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString(line); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if got := readLog(t, path); got != "first\nsecond\n" {
		t.Errorf("log = %q, want both lines", got)
	}

	if err := os.Truncate(path, maxLogSize+1); err != nil {
		t.Fatal(err)
	}
	file, err := openLog(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	if readLog(t, path) != "" || !fileExists(path+".old") {
		t.Error("a large log should be set aside")
	}
}

func TestRunWatchLogsToFile(t *testing.T) {
	home := isolate(t)
	path := filepath.Join(home, "paperflow.log")
	code, _ := capture(t, "", "watch", "--watch", filepath.Join(home, "missing"), "--no-notify", "--log-file", path)
	if code != 1 || !strings.Contains(readLog(t, path), "error: watching") {
		t.Errorf("watch = %d, log:\n%s", code, readLog(t, path))
	}
}

// Every log line would be a change to the log, which would be sorted.
func TestRunWatchRejectsLogInWatchDir(t *testing.T) {
	home := isolate(t)
	watchDir := filepath.Join(home, "inbox")
	if err := os.Mkdir(watchDir, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "linked.log")
	paths := []string{filepath.Join(watchDir, "paperflow.log")}
	if err := os.Symlink(paths[0], link); err == nil {
		paths = append(paths, link)
	}
	for _, path := range paths {
		code, out := capture(t, "", "watch", "--watch", watchDir, "--no-notify", "--dry-run", "--log-file", path)
		if code != 1 || !strings.Contains(out, "must not be in the watch directory") {
			t.Errorf("watch with log %s = %d:\n%s", path, code, out)
		}
	}
}
