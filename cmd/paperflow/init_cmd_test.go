package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/alcxyz/paperflow/internal/config"
)

func TestWriteTokenFile(t *testing.T) {
	for _, mode := range []os.FileMode{0, 0400, 0600, 0644, 0666} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			if runtime.GOOS == "windows" && mode == 0400 {
				t.Skip("Windows does not replace a read-only file")
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "token")
			if mode != 0 {
				if err := os.WriteFile(path, []byte("old synthetic value\n"), mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeTokenFile(path, "new synthetic value\n"); err != nil {
				t.Fatal(err)
			}
			assertSyntheticToken(t, path)
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Errorf("temporary file left behind: %v, %v", entries, err)
			}
		})
	}
}

func assertSyntheticToken(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Errorf("token mode = %v, want a regular file", info.Mode())
	}
	if _, err := config.CheckTokenAccess(path); err != nil {
		t.Error(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "new synthetic value\n" {
		t.Errorf("unexpected synthetic token content or read error: %v", err)
	}
}

func TestWriteTokenFileRejectsUnsuitableDestinations(t *testing.T) {
	for _, kind := range []string{"symlink", "dangling symlink", "directory", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "token")
			target := filepath.Join(t.TempDir(), "target")
			switch kind {
			case "fifo":
				makeFifo(t, path)
			case "directory":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			default:
				if kind == "symlink" {
					if err := os.WriteFile(target, []byte("old synthetic value"), 0644); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeTokenFile(path, "new synthetic value\n"); err == nil {
				t.Fatal("unsuitable destination accepted")
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) {
				t.Errorf("destination changed: %v", err)
			}
			switch kind {
			case "symlink":
				data, err := os.ReadFile(target)
				if err != nil || string(data) != "old synthetic value" {
					t.Error("symlink target changed")
				}
			case "dangling symlink":
				if _, err := os.Lstat(target); !os.IsNotExist(err) {
					t.Errorf("dangling target created: %v", err)
				}
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Errorf("temporary file left behind: %v, %v", entries, err)
			}
		})
	}
}

func TestWriteTokenFileReplacesHardLink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte("old synthetic value"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(other, path); err != nil {
		t.Fatal(err)
	}
	if err := writeTokenFile(path, "new synthetic value\n"); err != nil {
		t.Fatal(err)
	}
	assertSyntheticToken(t, path)
	data, err := os.ReadFile(other)
	if err != nil || string(data) != "old synthetic value" {
		t.Error("other hard link changed")
	}
}

func TestRunInitReplacesToken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	path := config.DefaultTokenPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old synthetic value"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := initAPI(t, config.DefaultConfigPath(), "https://paperless.example.com", "new synthetic value"); err != nil {
		t.Fatal(err)
	}
	if _, err := config.CheckTokenAccess(path); err != nil {
		t.Error(err)
	}
	cfg, err := config.LoadConfig(config.DefaultConfigPath(), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Check(); err != nil || cfg.Token != "new synthetic value" {
		t.Errorf("config after init: %v", err)
	}
}

// initAPI runs init for API ingestion, over an existing config if there is one.
func initAPI(t *testing.T, configPath, url, token string) error {
	t.Helper()
	answers := "\napi\n" + url + "\n" + token + "\n"
	if _, err := os.Stat(configPath); err == nil {
		answers = "y\n" + answers
	}
	return answerInit(t, configPath, answers)
}

func answerInit(t *testing.T, configPath, answers string) error {
	t.Helper()
	inputPath := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(inputPath, []byte(answers), 0600); err != nil {
		t.Fatal(err)
	}
	input, err := os.Open(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdin
	os.Stdin = input
	defer func() {
		os.Stdin = original
		_ = input.Close()
	}()
	return runInit(&options{configPath: configPath})
}

// Whatever goes wrong while moving to another server, whatever is left of the
// config, and whichever token file and URL a service keeps, no token reaches a
// server it is not for.
func TestInitNeverMixesServers(t *testing.T) {
	const first, second = "https://first.example.com", "https://second.example.com"
	setup := func(t *testing.T, configPath, url, token string) {
		t.Helper()
		if err := initAPI(t, configPath, url, token); err != nil {
			t.Fatal(err)
		}
	}
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name string
		// change moves a setup for first to second in some incomplete way, and
		// returns the flags paperflow is started with then.
		change func(t *testing.T, configPath, tokenPath string) config.Overrides
		works  bool // with a matching token
	}{
		{"complete", func(t *testing.T, configPath, _ string) config.Overrides {
			setup(t, configPath, second, "second token")
			return config.Overrides{}
		}, true},
		{"token not replaced", func(t *testing.T, configPath, tokenPath string) config.Overrides {
			// init rejects a symbolic link.
			if err := os.Rename(tokenPath, tokenPath+".real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tokenPath+".real", tokenPath); err != nil {
				t.Skip(err)
			}
			if err := initAPI(t, configPath, second, "second token"); err == nil {
				t.Fatal("init should fail")
			}
			return config.Overrides{}
		}, true}, // with the first server
		{"config not replaced", func(t *testing.T, configPath, _ string) config.Overrides {
			data, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			setup(t, configPath, second, "second token")
			write(t, configPath, string(data))
			return config.Overrides{}
		}, false},
		{"config of an earlier version not replaced", func(t *testing.T, configPath, _ string) config.Overrides {
			setup(t, configPath, second, "second token")
			write(t, configPath, fmt.Sprintf("ingest = \"api\"\npaperless_url = %q\n", first))
			return config.Overrides{}
		}, false},
		{"another config with the same token file", func(t *testing.T, _, _ string) config.Overrides {
			setup(t, filepath.Join(t.TempDir(), "other.toml"), second, "second token")
			return config.Overrides{}
		}, false},
		{"service with a token from a secrets manager", func(t *testing.T, configPath, _ string) config.Overrides {
			own := filepath.Join(t.TempDir(), "token")
			write(t, own, "first token\n")
			setup(t, configPath, second, "second token")
			return config.Overrides{TokenFile: own}
		}, false},
		{"service with its own copy of the token file", func(t *testing.T, configPath, _ string) config.Overrides {
			own := filepath.Join(t.TempDir(), "token")
			write(t, own, config.TokenFileContent(first, "first token"))
			setup(t, configPath, second, "second token")
			return config.Overrides{TokenFile: own}
		}, false},
		{"service with its own URL", func(t *testing.T, configPath, _ string) config.Overrides {
			setup(t, configPath, second, "second token")
			return config.Overrides{Ingest: config.IngestAPI, PaperlessURL: first}
		}, false},
		{"service with its own URL, then no ingestion", func(t *testing.T, configPath, _ string) config.Overrides {
			setup(t, configPath, second, "second token")
			if err := answerInit(t, configPath, "y\n\nnone\n"); err != nil {
				t.Fatal(err)
			}
			return config.Overrides{Ingest: config.IngestAPI, PaperlessURL: first}
		}, false},
		{"service with its own URL and a broken config, then no ingestion", func(t *testing.T, configPath, _ string) config.Overrides {
			setup(t, configPath, second, "second token")
			write(t, configPath, "not TOML")
			if err := answerInit(t, configPath, "y\n\nnone\n"); err != nil {
				t.Fatal(err)
			}
			return config.Overrides{Ingest: config.IngestAPI, PaperlessURL: first}
		}, false},
		{"overlapping init", func(t *testing.T, configPath, tokenPath string) config.Overrides {
			setup(t, configPath, second, "second token")
			write(t, tokenPath, config.TokenFileContent(first, "first token"))
			return config.Overrides{}
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			configPath, tokenPath := config.DefaultConfigPath(), config.DefaultTokenPath()
			setup(t, configPath, first, "first token")
			overrides := tt.change(t, configPath, tokenPath)
			cfg, err := config.LoadConfig(configPath, overrides)
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.Check(); (err == nil) != tt.works || (err != nil && !strings.Contains(err.Error(), "is not sent to")) {
				t.Errorf("Check = %v, want an error about the token: %v", err, !tt.works)
			}

			// The same with a config that was only partly written, for every service.
			complete, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			ownToken, ownFile := filepath.Join(dir, "token"), filepath.Join(dir, "file")
			write(t, ownToken, "first token\n")
			write(t, ownFile, config.TokenFileContent(first, "first token"))
			var services []config.Overrides
			for _, tokenFile := range []string{"", ownToken, ownFile} {
				for _, url := range []string{"", first} {
					services = append(services, config.Overrides{Ingest: config.IngestAPI, TokenFile: tokenFile, PaperlessURL: url})
				}
			}
			for n := range len(complete) + 1 {
				// A setting is complete with or without the end of its line.
				if n > 0 && n < len(complete) && complete[n-1] != '\n' && complete[n] != '\n' {
					continue
				}
				write(t, configPath, string(complete[:n]))
				for _, service := range services {
					cfg, err := config.LoadConfig(configPath, service)
					if err != nil {
						t.Fatalf("after %d bytes of the config: %v", n, err)
					}
					if cfg.Token == "" || cfg.PaperlessURL == "" {
						continue
					}
					if pair := cfg.PaperlessURL + " " + cfg.Token; pair != first+" first token" && pair != second+" second token" {
						t.Fatalf("after %d bytes of the config, another token would be sent to %s", n, cfg.PaperlessURL)
					}
				}
			}
		})
	}
}
