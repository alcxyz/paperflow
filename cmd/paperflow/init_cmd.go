package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/alcxyz/paperflow/internal/config"
)

func runInit(opts *options) error {
	configPath := config.ExpandTilde(opts.configPath)
	defaults := config.DefaultConfig()

	reader := bufio.NewReader(os.Stdin)

	// Check if config already exists.
	if _, err := os.Stat(configPath); err == nil {
		fmt.Printf("Config already exists at %s\n", configPath)
		fmt.Print("Update existing config? [y/N] ")
		answer, _ := reader.ReadString('\n')
		answer = strings.TrimSpace(strings.ToLower(answer))
		if answer != "y" && answer != "yes" {
			fmt.Println("Aborted.")
			return nil
		}
	}

	fmt.Println("paperflow setup")
	fmt.Println()

	// Watch directory.
	fmt.Print("Directory to watch [~/Documents]: ")
	watchDir, _ := reader.ReadString('\n')
	watchDir = strings.TrimSpace(watchDir)
	if watchDir == "" {
		watchDir = "~/Documents"
	}

	// Ingestion method.
	fmt.Print("Ingestion method (directory, api, none) [none]: ")
	ingest, _ := reader.ReadString('\n')
	ingest = strings.TrimSpace(strings.ToLower(ingest))
	if ingest == "" {
		ingest = "none"
	}
	if ingest != config.IngestDirectory && ingest != config.IngestAPI && ingest != config.IngestNone {
		return fmt.Errorf("invalid ingestion method: %s", ingest)
	}

	var ingestDir, archiveDir, archiveAfter, paperlessURL, token string

	switch ingest {
	case config.IngestDirectory:
		fmt.Print("Ingest directory [~/paperless-ingest]: ")
		ingestDir, _ = reader.ReadString('\n')
		ingestDir = strings.TrimSpace(ingestDir)
		if ingestDir == "" {
			ingestDir = "~/paperless-ingest"
		}

		fmt.Print("Archive ingested files to prevent re-ingestion on Paperless restart? [y/N] ")
		archiveAnswer, _ := reader.ReadString('\n')
		archiveAnswer = strings.TrimSpace(strings.ToLower(archiveAnswer))
		if archiveAnswer == "y" || archiveAnswer == "yes" {
			fmt.Print("Archive directory [~/paperflow-archive]: ")
			archiveDir, _ = reader.ReadString('\n')
			archiveDir = strings.TrimSpace(archiveDir)
			if archiveDir == "" {
				archiveDir = "~/paperflow-archive"
			}
			fmt.Print("Archive delay [5m]: ")
			archiveAfter, _ = reader.ReadString('\n')
			archiveAfter = strings.TrimSpace(archiveAfter)
			if archiveAfter == "" {
				archiveAfter = "5m"
			}
		}

	case config.IngestAPI:
		fmt.Print("Paperless URL (e.g. https://paperless.example.com): ")
		paperlessURL, _ = reader.ReadString('\n')
		paperlessURL = strings.TrimSpace(paperlessURL)
		if paperlessURL == "" {
			return fmt.Errorf("paperless URL is required for API ingestion")
		}

		fmt.Print("Paperless API token: ")
		token, _ = reader.ReadString('\n')
		token = strings.TrimSpace(token)
		if token == "" {
			return fmt.Errorf("API token is required for API ingestion")
		}
	}

	// Build the config file content.
	var b strings.Builder
	fmt.Fprintf(&b, "# paperflow config\n\n")
	fmt.Fprintf(&b, "watch_dir = %q\n", watchDir)
	fmt.Fprintf(&b, "settle_delay = %q\n", defaults.SettleDelay)
	fmt.Fprintf(&b, "ingest = %q\n", ingest)

	if ingest == config.IngestDirectory {
		fmt.Fprintf(&b, "ingest_dir = %q\n", ingestDir)
		if archiveDir != "" {
			fmt.Fprintf(&b, "ingest_archive_dir = %q\n", archiveDir)
			fmt.Fprintf(&b, "ingest_archive_after = %q\n", archiveAfter)
		}
	}
	if ingest == config.IngestAPI {
		fmt.Fprintf(&b, "paperless_url = %q\n", paperlessURL)
		fmt.Fprintf(&b, "# Token stored separately in %s\n", config.DefaultTokenPath())
	}

	n := defaults.Notifications
	fmt.Fprintf(&b, "\n[notifications]\nenabled = %t\nbatch_window = %q\napp_name = %q\n", n.Enabled, n.BatchWindow, n.AppName)

	b.WriteString("\n[buckets]\n")
	var names []string
	for name := range defaults.Buckets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(&b, "%s = %s\n", name, tomlList(defaults.Buckets[name]))
	}

	fmt.Fprintf(&b, "\n[ingest_types]\ntypes = %s\n", tomlList(defaults.IngestTypes.Types))
	fmt.Fprintf(&b, "\n[exclude]\npatterns = %s\n", tomlList(defaults.Exclude.Patterns))

	// Ensure config directory exists.
	configDir := filepath.Dir(configPath)
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}

	// Prepare the token and open the config before changing either.
	tokenPath, tokenTemp := config.DefaultTokenPath(), ""
	if token != "" {
		if err := os.MkdirAll(filepath.Dir(tokenPath), 0700); err != nil {
			return fmt.Errorf("creating token directory: %w", err)
		}
		var err error
		if tokenTemp, err = prepareToken(tokenPath, token); err != nil {
			return fmt.Errorf("writing token: %w", err)
		}
		defer func() { _ = os.Remove(tokenTemp) }()
	}
	configFile, err := os.OpenFile(configPath, os.O_WRONLY|os.O_CREATE, 0644)
	if err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	defer func() { _ = configFile.Close() }()

	// Remove the earlier token before the config names another server, so that a
	// failure from here on does not leave it to be sent there.
	if tokenTemp != "" {
		if err := os.Remove(tokenPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("replacing the earlier token: %w", err)
		}
	}

	// Write config file.
	err = configFile.Truncate(0)
	if err == nil {
		_, err = configFile.WriteString(b.String())
	}
	if closeErr := configFile.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	fmt.Printf("Config written to %s\n", configPath)

	if tokenTemp != "" {
		if err := os.Rename(tokenTemp, tokenPath); err != nil {
			return fmt.Errorf("writing token: %w", err)
		}
		fmt.Printf("Token written to %s\n", tokenPath)
	}

	fmt.Println("\nSetup complete. Run 'paperflow watch' to start.")
	return nil
}

// tomlList formats values as a TOML array of strings.
func tomlList(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = strconv.Quote(v)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// prepareToken writes token to a complete owner-only file beside path and
// returns its name, to be renamed to path. That leaves any other hard links
// unchanged. An existing path must be a regular file of the current user.
func prepareToken(path, token string) (string, error) {
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("token destination is not a regular file: %s", path)
		}
		owned, err := ownedByCurrentUser(path, info)
		if err != nil {
			return "", fmt.Errorf("checking the owner of the token destination: %w", err)
		}
		if !owned {
			return "", fmt.Errorf("token destination is not owned by the current user: %s", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	tmp, err := createPrivateTemp(filepath.Dir(path), ".paperflow-token-*")
	if err != nil {
		return "", err
	}
	// Some file systems, such as exFAT, accept the access settings and ignore
	// them. Check before the token is in the file.
	if _, err = config.CheckTokenAccess(tmp.Name()); err != nil {
		err = fmt.Errorf("%s cannot protect the token, keep it elsewhere and set --paperless-token-file: %w", filepath.Dir(path), err)
	}
	if err == nil {
		_, err = tmp.WriteString(token + "\n")
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}
