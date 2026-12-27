package config

import (
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Ingestion methods accepted in Config.Ingest.
const (
	IngestNone      = "none"
	IngestDirectory = "directory"
	IngestAPI       = "api"
)

// Config represents the paperflow configuration.
type Config struct {
	WatchDir    string `toml:"watch_dir"`
	SettleDelay string `toml:"settle_delay"`
	Ingest      string `toml:"ingest"`
	IngestDir   string `toml:"ingest_dir"`

	PaperlessURL string `toml:"paperless_url"`
	// TokenNeedsServer is set by init. A token for the URL in the config is then
	// only used if its file names that server.
	TokenNeedsServer bool `toml:"paperless_token_needs_server"`

	IngestArchiveDir   string `toml:"ingest_archive_dir"`
	IngestArchiveAfter string `toml:"ingest_archive_after"`

	Notifications NotificationsConfig `toml:"notifications"`
	Buckets       map[string][]string `toml:"buckets"`
	IngestTypes   IngestTypesConfig   `toml:"ingest_types"`
	Exclude       ExcludeConfig       `toml:"exclude"`

	// DryRun is set via flag only, not in the config file.
	DryRun bool `toml:"-"`

	// TokenFile is the path of the Paperless API token file. It is set via
	// environment or flag only, keeping config.toml free of secret wiring.
	TokenFile string `toml:"-"`

	// Token is loaded from TokenFile, not from config.toml. It is empty if it
	// is refused, see tokenRefused.
	Token string `toml:"-"`

	tokenRefused string // why the token is not sent to PaperlessURL
}

// NotificationsConfig holds notification settings.
type NotificationsConfig struct {
	Enabled     bool   `toml:"enabled"`
	BatchWindow string `toml:"batch_window"`
	AppName     string `toml:"app_name"`
}

// IngestTypesConfig holds the list of ingestible file types.
type IngestTypesConfig struct {
	Types []string `toml:"types"`
}

// ExcludeConfig holds glob patterns for files to ignore.
type ExcludeConfig struct {
	Patterns []string `toml:"patterns"`
}

// Overrides holds command-line values, which take precedence over the config
// file and environment. Empty strings and false leave a setting unchanged.
type Overrides struct {
	WatchDir           string
	SettleDelay        string
	Ingest             string
	IngestDir          string
	IngestArchiveDir   string
	IngestArchiveAfter string
	PaperlessURL       string
	TokenFile          string
	NoNotify           bool
	DryRun             bool
}

// DefaultConfig returns a config with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		WatchDir:           "~/Documents",
		SettleDelay:        "2s",
		Ingest:             IngestNone,
		IngestDir:          "~/paperless-ingest",
		IngestArchiveAfter: "5m",
		TokenFile:          DefaultTokenPath(),
		Notifications: NotificationsConfig{
			Enabled:     true,
			BatchWindow: "3s",
			AppName:     "Paperflow",
		},
		Buckets: map[string][]string{
			"pdf":    {"pdf"},
			"images": {"jpg", "jpeg", "png", "gif", "webp", "tiff", "tif"},
			"docx":   {"docx", "doc", "odt", "rtf"},
			"xlsx":   {"xlsx", "xls", "ods"},
		},
		IngestTypes: IngestTypesConfig{
			Types: []string{"pdf", "jpg", "jpeg", "png", "gif", "webp", "tiff", "tif", "docx", "odt", "xlsx"},
		},
		Exclude: ExcludeConfig{
			Patterns: []string{"*.tmp", "*.part", "~$*", ".~lock.*"},
		},
	}
}

// XDGConfigHome returns $XDG_CONFIG_HOME. When it is unset, it returns
// ~/.config, or %AppData% on Windows.
func XDGConfigHome() string {
	if configHome := os.Getenv("XDG_CONFIG_HOME"); configHome != "" {
		return configHome
	}
	if runtime.GOOS == "windows" {
		if appData, err := os.UserConfigDir(); err == nil {
			return appData
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "~"
	}
	return filepath.Join(home, ".config")
}

// DefaultConfigPath returns the default config file path, respecting XDG.
func DefaultConfigPath() string {
	return filepath.Join(XDGConfigHome(), "paperflow", "config.toml")
}

// DefaultTokenPath returns the default token file path, respecting XDG.
func DefaultTokenPath() string {
	return filepath.Join(XDGConfigHome(), "paperflow", "token")
}

// StateDir returns the directory for data paperflow keeps between runs,
// respecting XDG. Its default is below ~/.local/state, or %LocalAppData% on
// Windows.
func StateDir() string {
	stateHome := os.Getenv("XDG_STATE_HOME")
	if stateHome == "" && runtime.GOOS == "windows" {
		stateHome, _ = os.UserCacheDir()
	}
	if stateHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "~"
		}
		stateHome = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(stateHome, "paperflow")
}

// LoadConfig builds the configuration from defaults, the config file at path
// (if it exists), PAPERFLOW_ environment variables, and o, in increasing
// order of precedence. Paths are made absolute, and the API token is loaded
// when API ingestion is selected.
func LoadConfig(path string, o Overrides) (*Config, error) {
	cfg := DefaultConfig()
	if err := cfg.loadFile(ExpandTilde(path)); err != nil {
		return nil, err
	}
	fileURL := cfg.PaperlessURL
	cfg.PaperlessURL = ""
	applyEnvOverrides(cfg)
	o.apply(cfg)
	urlFromFile := cfg.PaperlessURL == ""
	if urlFromFile {
		cfg.PaperlessURL = fileURL
	}

	cfg.WatchDir = AbsPath(cfg.WatchDir)
	cfg.IngestDir = AbsPath(cfg.IngestDir)
	cfg.IngestArchiveDir = AbsPath(cfg.IngestArchiveDir)
	cfg.TokenFile = AbsPath(cfg.TokenFile)

	if cfg.Ingest == IngestAPI {
		token, server, err := LoadToken(cfg.TokenFile)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("loading token: %w", err)
		}
		cfg.Token = token
		if server != "" && !sameServer(server, cfg.PaperlessURL) {
			cfg.Token, cfg.tokenRefused = "", "was entered for another server"
		} else if server == "" && token != "" && urlFromFile && cfg.TokenNeedsServer {
			cfg.Token, cfg.tokenRefused = "", "has no second line \"server: <URL>\" that says which server it is for"
		}
	}

	return cfg, nil
}

// loadFile decodes the config file over the current values. Settings the file
// omits keep their defaults. A missing file is not an error.
func (c *Config) loadFile(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading config: %w", err)
	}

	// Configured buckets replace the defaults instead of merging with them.
	defaultBuckets := c.Buckets
	c.Buckets = nil
	if err := toml.Unmarshal(data, c); err != nil {
		return fmt.Errorf("parsing config: %w", err)
	}
	if c.Buckets == nil {
		c.Buckets = defaultBuckets
	}
	return nil
}

// TokenFileContent returns the content of a token file for a token that was
// entered for the server at paperlessURL.
func TokenFileContent(paperlessURL, token string) string {
	return token + "\n" + tokenServerPrefix + paperlessURL + "\n"
}

const tokenServerPrefix = "server: "

// LoadToken reads the API token from path and warns about loose permissions. The
// server is the URL the token was entered for, or empty if the file holds only a
// token.
func LoadToken(path string) (token, server string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	if _, err := CheckTokenAccess(path); err != nil {
		log.Printf("warning: %v", err)
	}

	// The errors must not contain anything from the file.
	token, rest, _ := strings.Cut(strings.TrimSpace(string(data)), "\n")
	token, rest = strings.TrimSpace(token), strings.TrimSpace(rest)
	if strings.HasPrefix(token, strings.TrimSpace(tokenServerPrefix)) {
		return "", "", fmt.Errorf("%s has no token before the line \"%s<URL>\"", path, tokenServerPrefix)
	}
	if rest == "" {
		return token, "", nil
	}
	server, ok := strings.CutPrefix(rest, tokenServerPrefix)
	if !ok || strings.Contains(server, "\n") {
		return "", "", fmt.Errorf("%s has more than a token and a line \"%s<URL>\"", path, tokenServerPrefix)
	}
	return token, strings.TrimSpace(server), nil
}

// sameServer reports whether two URLs name the same server, which only a
// trailing slash does not change.
func sameServer(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

// applyEnvOverrides applies PAPERFLOW_ environment variable overrides to config.
func applyEnvOverrides(cfg *Config) {
	setIfNotEmpty(&cfg.WatchDir, os.Getenv("PAPERFLOW_WATCH_DIR"))
	setIfNotEmpty(&cfg.SettleDelay, os.Getenv("PAPERFLOW_SETTLE_DELAY"))
	setIfNotEmpty(&cfg.Ingest, os.Getenv("PAPERFLOW_INGEST"))
	setIfNotEmpty(&cfg.IngestDir, os.Getenv("PAPERFLOW_INGEST_DIR"))
	setIfNotEmpty(&cfg.PaperlessURL, os.Getenv("PAPERFLOW_PAPERLESS_URL"))
	setIfNotEmpty(&cfg.TokenFile, os.Getenv("PAPERFLOW_PAPERLESS_TOKEN_FILE"))
	setIfNotEmpty(&cfg.IngestArchiveDir, os.Getenv("PAPERFLOW_INGEST_ARCHIVE_DIR"))
	setIfNotEmpty(&cfg.IngestArchiveAfter, os.Getenv("PAPERFLOW_INGEST_ARCHIVE_AFTER"))
	if v := os.Getenv("PAPERFLOW_NO_NOTIFY"); v == "1" || v == "true" {
		cfg.Notifications.Enabled = false
	}
}

func (o Overrides) apply(cfg *Config) {
	setIfNotEmpty(&cfg.WatchDir, o.WatchDir)
	setIfNotEmpty(&cfg.SettleDelay, o.SettleDelay)
	setIfNotEmpty(&cfg.Ingest, o.Ingest)
	setIfNotEmpty(&cfg.IngestDir, o.IngestDir)
	setIfNotEmpty(&cfg.PaperlessURL, o.PaperlessURL)
	setIfNotEmpty(&cfg.TokenFile, o.TokenFile)
	setIfNotEmpty(&cfg.IngestArchiveDir, o.IngestArchiveDir)
	setIfNotEmpty(&cfg.IngestArchiveAfter, o.IngestArchiveAfter)
	if o.NoNotify {
		cfg.Notifications.Enabled = false
	}
	if o.DryRun {
		cfg.DryRun = true
	}
}

func setIfNotEmpty(dst *string, value string) {
	if value != "" {
		*dst = value
	}
}

// Check reports settings that would keep paperflow from running correctly.
// It reads the filesystem only to recognize different names for the same
// directory, and does not use the network. Multiple problems are joined.
func (c *Config) Check() error {
	var errs []error

	if c.WatchDir == "" {
		errs = append(errs, errors.New("watch_dir: must be set"))
	}
	errs = append(errs, checkDuration("settle_delay", c.SettleDelay))
	errs = append(errs, checkDuration("notifications.batch_window", c.Notifications.BatchWindow))

	switch c.Ingest {
	case IngestNone:
	case IngestDirectory:
		// Files paperflow puts in watch_dir would be sorted and ingested again.
		// Files archived in ingest_dir would be consumed again by Paperless.
		if c.IngestDir == "" {
			errs = append(errs, errors.New("ingest_dir: must be set for directory ingestion"))
		} else if SameDir(c.IngestDir, c.WatchDir) {
			errs = append(errs, errors.New("ingest_dir: must differ from watch_dir"))
		}
		if c.IngestArchiveDir != "" {
			errs = append(errs, checkDuration("ingest_archive_after", c.IngestArchiveAfter))
			if SameDir(c.IngestArchiveDir, c.WatchDir) {
				errs = append(errs, errors.New("ingest_archive_dir: must differ from watch_dir"))
			}
			if SameDir(c.IngestArchiveDir, c.IngestDir) {
				errs = append(errs, errors.New("ingest_archive_dir: must differ from ingest_dir"))
			}
		}
	case IngestAPI:
		if u, err := url.Parse(c.PaperlessURL); err != nil || u.Scheme == "" || u.Host == "" {
			errs = append(errs, fmt.Errorf("paperless_url: must be an absolute URL for API ingestion (got %q)", c.PaperlessURL))
		}
		if c.tokenRefused != "" {
			enter := "Run 'paperflow init' to enter the token of that server"
			if c.TokenFile != DefaultTokenPath() {
				enter = "Put the token of that server in the file"
			}
			errs = append(errs, fmt.Errorf("token: the token in %s %s, so it is not sent to paperless_url. %s, or, only if you are sure that this token belongs to it, set the line \"server: <URL>\" to paperless_url", c.TokenFile, c.tokenRefused, enter))
		} else if c.Token == "" {
			errs = append(errs, fmt.Errorf("token: no Paperless API token found in %s", c.TokenFile))
		}
	default:
		errs = append(errs, fmt.Errorf("ingest: unknown method %q (must be directory, api, or none)", c.Ingest))
	}

	errs = append(errs, checkBuckets(c.Buckets)...)

	for _, pattern := range c.Exclude.Patterns {
		if err := checkPattern(pattern); err != nil {
			errs = append(errs, fmt.Errorf("exclude: invalid pattern %q: %w", pattern, err))
		}
	}

	return errors.Join(errs...)
}

// checkBuckets reports extensions that belong to more than one bucket. Files
// with such an extension would be sorted into either bucket at random.
// Extensions are compared as bucket.GetBucket matches them.
func checkBuckets(buckets map[string][]string) []error {
	names := make([]string, 0, len(buckets))
	for name := range buckets {
		names = append(names, name)
	}
	sort.Strings(names)

	var errs []error
	owner := make(map[string]string)
	for _, name := range names {
		for _, ext := range buckets[name] {
			ext = strings.ToLower(ext)
			first, ok := owner[ext]
			if !ok {
				owner[ext] = name
			} else if first != name {
				errs = append(errs, fmt.Errorf("buckets: extension %q is in both %q and %q", ext, first, name))
			}
		}
	}
	return errs
}

// SameDir reports whether a and b name the same directory, also through
// symbolic links or, for existing directories, any other alias. Neither has to
// exist yet.
func SameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if resolvePath(a) == resolvePath(b) {
		return true
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// resolvePath resolves symbolic links in path, including those to a target that
// does not exist yet.
func resolvePath(path string) string {
	const maxLinks = 40
	return resolveLinks(path, maxLinks)
}

func resolveLinks(path string, maxLinks int) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	if target, err := os.Readlink(path); err == nil && maxLinks > 0 {
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		return resolveLinks(target, maxLinks-1)
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(resolveLinks(parent, maxLinks), filepath.Base(path))
}

// checkPattern reports whether pattern is a valid filepath.Match pattern.
// Match stops validating at the first chunk that fails to match, so each
// star-separated chunk is checked on its own (splitting as Match does).
func checkPattern(pattern string) error {
	for pattern != "" {
		pattern = strings.TrimLeft(pattern, "*")
		inClass := false
		i := 0
	scan:
		for ; i < len(pattern); i++ {
			switch pattern[i] {
			case '\\':
				if runtime.GOOS != "windows" && i+1 < len(pattern) {
					i++
				}
			case '[':
				inClass = true
			case ']':
				inClass = false
			case '*':
				if !inClass {
					break scan
				}
			}
		}
		if _, err := filepath.Match(pattern[:i], ""); err != nil {
			return err
		}
		pattern = pattern[i:]
	}
	return nil
}

func checkDuration(name, value string) error {
	d, err := time.ParseDuration(value)
	if err != nil {
		return fmt.Errorf("%s: invalid duration %q", name, value)
	}
	if d < 0 {
		return fmt.Errorf("%s: must not be negative (%s)", name, value)
	}
	return nil
}

// AbsPath expands a leading ~ and returns a clean absolute path. Empty paths
// stay empty.
func AbsPath(path string) string {
	if path == "" {
		return ""
	}
	path = ExpandTilde(path)
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// ExpandTilde replaces a leading ~ with the user's home directory. On Windows,
// a backslash can follow it too.
func ExpandTilde(path string) string {
	if !strings.HasPrefix(path, "~") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return home
	}
	if os.IsPathSeparator(path[1]) {
		return filepath.Join(home, path[2:])
	}
	return path
}
