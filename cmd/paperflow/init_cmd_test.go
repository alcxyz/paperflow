package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
			if err := writeTokenFile(path, "new synthetic value"); err != nil {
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

func writeTokenFile(path, token string) error {
	tmp, err := prepareToken(path, token)
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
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
			if err := writeTokenFile(path, "new synthetic value"); err == nil {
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
	if err := writeTokenFile(path, "new synthetic value"); err != nil {
		t.Fatal(err)
	}
	assertSyntheticToken(t, path)
	data, err := os.ReadFile(other)
	if err != nil || string(data) != "old synthetic value" {
		t.Error("other hard link changed")
	}
}

func TestRunInitReplacesToken(t *testing.T) {
	path := setUpToken(t)
	if err := runInitForAPI(t); err != nil {
		t.Fatal(err)
	}
	assertSyntheticToken(t, path)
}

// The earlier token must not end up beside the address of another server.
func TestRunInitTokenFailureKeepsConfig(t *testing.T) {
	path := setUpToken(t)
	target := filepath.Join(t.TempDir(), "token")
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symbolic links are not available: %v", err)
	}
	if err := runInitForAPI(t); err == nil || fileExists(config.DefaultConfigPath()) {
		t.Fatalf("init = %v, want an error and no new config", err)
	}

	const before = `paperless_url = "https://earlier.example.com"`
	writeFile(t, config.DefaultConfigPath(), before)

	if err := runInitForAPI(t); err == nil {
		t.Fatal("init should report that it cannot replace the token")
	}
	if got := readLog(t, config.DefaultConfigPath()); got != before {
		t.Errorf("config was changed to:\n%s", got)
	}
}

func TestRunInitConfigFailureKeepsToken(t *testing.T) {
	path := setUpToken(t)
	// A directory cannot be written as a config file.
	if err := os.Mkdir(config.DefaultConfigPath(), 0755); err != nil {
		t.Fatal(err)
	}
	if err := runInitForAPI(t); err == nil {
		t.Fatal("init should report that it cannot write the config")
	}
	if got := readLog(t, path); got != "old synthetic value" {
		t.Error("the earlier token was changed")
	}
}

// If the earlier token cannot be removed, nothing changes.
func TestRunInitKeepsConfigWhenTheTokenStays(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows keeps an open file from being removed")
	}
	path := setUpToken(t)
	const before = `paperless_url = "https://earlier.example.com"`
	writeFile(t, config.DefaultConfigPath(), before)
	inUse, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inUse.Close() }()

	if err := runInitForAPI(t); err == nil {
		t.Fatal("init should report that it cannot replace the token")
	}
	if got := readLog(t, config.DefaultConfigPath()); got != before {
		t.Errorf("config was changed to:\n%s", got)
	}
}

// setUpToken creates an earlier token and returns its path.
func setUpToken(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := config.DefaultTokenPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old synthetic value"), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// runInitForAPI answers init's questions with API ingestion.
func runInitForAPI(t *testing.T) error {
	t.Helper()
	answers := "\napi\nhttps://paperless.example.com\nnew synthetic value\n"
	if fileExists(config.DefaultConfigPath()) {
		answers = "y\n" + answers
	}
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
	return runInit(&options{configPath: config.DefaultConfigPath()})
}
