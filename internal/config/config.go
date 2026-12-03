package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// Config holds runtime settings and resolved messaging paths for the daemon.
type Config struct {
	EnvFilePath           string
	BaseDir               string
	ComputerName          string
	MessagingDir          string
	InboxDir              string
	ProcessingDir         string
	CompletedDir          string
	ArchiveDir            string
	ArtifactsDir          string
	ScriptType            string
	ShellPath             string
	DefaultRunAsUser      string
	ForceRunAsUser        bool
	ServiceUser           string
	DefaultPersona        string
	PollInterval          time.Duration
	LogRotationInterval   time.Duration
	LogFlushInterval      time.Duration
	MaxConcurrentJobs     int
	DefaultJobTimeout     time.Duration
	ShutdownGracePeriod   time.Duration
	DaemonLogFile         string
	InboxSettleDelay      time.Duration
	FileOpMaxRetries      int
	FileOpRetryBackoff    time.Duration
	GDriveEnabled         bool
	GDriveCredentialsFile string
	GDriveTokenFile       string
	GDriveFolderID        string
	GDriveFolderName      string
	GDrivePollInterval    time.Duration
	RcloneEnabled         bool
	RcloneBin             string
	RcloneConfigFile      string
	RcloneRemote          string
	RclonePollInterval    time.Duration
}

// Load reads configuration from envPath (if non-empty) or discovers .env from the
// executable directory or current working directory. Real OS environment
// variables take precedence over .env entries.
func Load(envPath string) (*Config, error) {
	resolvedEnvPath, baseDir, err := locateEnvFile(envPath)
	if err != nil {
		return nil, err
	}

	fileVars := map[string]string{}
	if resolvedEnvPath != "" {
		fileVars, err = godotenv.Read(resolvedEnvPath)
		if err != nil {
			return nil, fmt.Errorf("read env file %q: %w", resolvedEnvPath, err)
		}
	}

	get := func(key, def string) string {
		if v, ok := os.LookupEnv(key); ok {
			return strings.TrimSpace(v)
		}
		if v, ok := fileVars[key]; ok {
			return strings.TrimSpace(v)
		}
		return def
	}

	cfg := &Config{
		EnvFilePath:  resolvedEnvPath,
		BaseDir:      baseDir,
		ComputerName:     get("COMPUTER_NAME", ""),
		ScriptType:       strings.ToLower(get("SCRIPT_TYPE", "auto")),
		ShellPath:        get("SHELL_PATH", ""),
		DefaultRunAsUser: get("DEFAULT_RUN_AS_USER", ""),
		ServiceUser:      get("SERVICE_USER", ""),
		DefaultPersona:   strings.ToLower(get("DEFAULT_PERSONA", "auto")),
	}

	forceRunAsStr := get("FORCE_RUN_AS_USER", "false")
	forceRunAs, err := strconv.ParseBool(forceRunAsStr)
	if err != nil {
		return nil, fmt.Errorf("invalid FORCE_RUN_AS_USER %q: must be true or false", forceRunAsStr)
	}
	cfg.ForceRunAsUser = forceRunAs

	switch cfg.DefaultPersona {
	case "auto", "tech-support", "coding-agent":
	default:
		return nil, fmt.Errorf("invalid DEFAULT_PERSONA %q: must be one of auto, tech-support, coding-agent", cfg.DefaultPersona)
	}

	if cfg.ComputerName == "" || strings.EqualFold(cfg.ComputerName, "auto") {
		host, hErr := os.Hostname()
		if hErr != nil || strings.TrimSpace(host) == "" {
			cfg.ComputerName = "default"
		} else {
			cfg.ComputerName = strings.ToLower(strings.TrimSpace(host))
		}
	}
	if strings.ContainsAny(cfg.ComputerName, `/\`) || strings.Contains(cfg.ComputerName, "..") {
		return nil, fmt.Errorf("invalid COMPUTER_NAME %q: must not contain path separators or '..'", cfg.ComputerName)
	}

	messagingRaw := get("MESSAGING_DIR", "messaging")
	if messagingRaw == "" {
		return nil, errors.New("MESSAGING_DIR must not be empty")
	}
	cfg.MessagingDir = resolvePath(baseDir, messagingRaw)
	cfg.InboxDir = filepath.Join(cfg.MessagingDir, "inbox")
	cfg.ProcessingDir = filepath.Join(cfg.MessagingDir, "processing")
	cfg.CompletedDir = filepath.Join(cfg.MessagingDir, "completed")
	cfg.ArchiveDir = filepath.Join(cfg.MessagingDir, "archive")
	cfg.ArtifactsDir = filepath.Join(cfg.MessagingDir, "artifacts")

	if logRaw := get("DAEMON_LOG_FILE", ""); logRaw != "" {
		cfg.DaemonLogFile = resolvePath(baseDir, logRaw)
	}

	if cfg.PollInterval, err = parsePositiveDuration("POLL_INTERVAL", get("POLL_INTERVAL", "1s")); err != nil {
		return nil, err
	}
	if cfg.LogRotationInterval, err = parsePositiveDuration("LOG_ROTATION_INTERVAL", get("LOG_ROTATION_INTERVAL", "60s")); err != nil {
		return nil, err
	}
	if cfg.LogFlushInterval, err = parsePositiveDuration("LOG_FLUSH_INTERVAL", get("LOG_FLUSH_INTERVAL", "5s")); err != nil {
		return nil, err
	}
	if cfg.DefaultJobTimeout, err = parseNonNegativeDuration("DEFAULT_JOB_TIMEOUT", get("DEFAULT_JOB_TIMEOUT", "0")); err != nil {
		return nil, err
	}
	if cfg.ShutdownGracePeriod, err = parseNonNegativeDuration("SHUTDOWN_GRACE_PERIOD", get("SHUTDOWN_GRACE_PERIOD", "30s")); err != nil {
		return nil, err
	}

	maxConcStr := get("MAX_CONCURRENT_JOBS", "10")
	maxConc, err := strconv.Atoi(maxConcStr)
	if err != nil || maxConc < 0 {
		return nil, fmt.Errorf("invalid MAX_CONCURRENT_JOBS %q: must be an integer >= 0", maxConcStr)
	}
	cfg.MaxConcurrentJobs = maxConc

	switch cfg.ScriptType {
	case "auto", "ps1", "bat", "sh":
	default:
		return nil, fmt.Errorf("invalid SCRIPT_TYPE %q: must be one of auto, ps1, bat, sh", cfg.ScriptType)
	}

	if cfg.InboxSettleDelay, err = parseNonNegativeDuration("INBOX_SETTLE_DELAY", get("INBOX_SETTLE_DELAY", "2s")); err != nil {
		return nil, err
	}

	retriesStr := get("FILE_OP_MAX_RETRIES", "5")
	retries, err := strconv.Atoi(retriesStr)
	if err != nil || retries < 0 {
		return nil, fmt.Errorf("invalid FILE_OP_MAX_RETRIES %q: must be an integer >= 0", retriesStr)
	}
	cfg.FileOpMaxRetries = retries

	if cfg.FileOpMaxRetries > 0 {
		if cfg.FileOpRetryBackoff, err = parsePositiveDuration("FILE_OP_RETRY_BACKOFF", get("FILE_OP_RETRY_BACKOFF", "100ms")); err != nil {
			return nil, err
		}
	} else {
		if cfg.FileOpRetryBackoff, err = parseNonNegativeDuration("FILE_OP_RETRY_BACKOFF", get("FILE_OP_RETRY_BACKOFF", "100ms")); err != nil {
			return nil, err
		}
	}

	gdriveEnabledStr := get("GDRIVE_ENABLED", "false")
	gdriveEnabled, err := strconv.ParseBool(gdriveEnabledStr)
	if err != nil {
		return nil, fmt.Errorf("invalid GDRIVE_ENABLED %q: must be true or false", gdriveEnabledStr)
	}
	cfg.GDriveEnabled = gdriveEnabled

	if credsRaw := get("GDRIVE_CREDENTIALS_FILE", "gdrive_credentials.json"); credsRaw != "" {
		cfg.GDriveCredentialsFile = resolvePath(baseDir, credsRaw)
	}
	if tokenRaw := get("GDRIVE_TOKEN_FILE", "gdrive_token.json"); tokenRaw != "" {
		cfg.GDriveTokenFile = resolvePath(baseDir, tokenRaw)
	}
	cfg.GDriveFolderID = get("GDRIVE_FOLDER_ID", "")
	cfg.GDriveFolderName = get("GDRIVE_FOLDER_NAME", "RemoteControlMessaging")
	if cfg.GDrivePollInterval, err = parsePositiveDuration("GDRIVE_POLL_INTERVAL", get("GDRIVE_POLL_INTERVAL", "5s")); err != nil {
		return nil, err
	}

	if cfg.GDriveEnabled {
		if cfg.GDriveFolderID == "" && cfg.GDriveFolderName == "" {
			return nil, errors.New("when GDRIVE_ENABLED=true, either GDRIVE_FOLDER_ID or GDRIVE_FOLDER_NAME must be set")
		}
		if cfg.GDriveCredentialsFile == "" {
			return nil, errors.New("when GDRIVE_ENABLED=true, GDRIVE_CREDENTIALS_FILE must not be empty")
		}
		if cfg.GDriveTokenFile == "" {
			return nil, errors.New("when GDRIVE_ENABLED=true, GDRIVE_TOKEN_FILE must not be empty")
		}
	}

	rcloneEnabledStr := get("RCLONE_ENABLED", "false")
	rcloneEnabled, err := strconv.ParseBool(rcloneEnabledStr)
	if err != nil {
		return nil, fmt.Errorf("invalid RCLONE_ENABLED %q: must be true or false", rcloneEnabledStr)
	}
	cfg.RcloneEnabled = rcloneEnabled

	rcloneBinRaw := get("RCLONE_BIN", "")
	if rcloneBinRaw != "" && filepath.Base(rcloneBinRaw) != rcloneBinRaw {
		cfg.RcloneBin = resolvePath(baseDir, rcloneBinRaw)
	} else {
		cfg.RcloneBin = rcloneBinRaw
	}

	if rcloneCfgRaw := get("RCLONE_CONFIG_FILE", "rclone.conf"); rcloneCfgRaw != "" {
		cfg.RcloneConfigFile = resolvePath(baseDir, rcloneCfgRaw)
	}

	cfg.RcloneRemote = strings.TrimRight(get("RCLONE_REMOTE", "gdrive:RemoteControlMessaging"), "/")
	if cfg.RclonePollInterval, err = parsePositiveDuration("RCLONE_POLL_INTERVAL", get("RCLONE_POLL_INTERVAL", "5s")); err != nil {
		return nil, err
	}

	if cfg.GDriveEnabled && cfg.RcloneEnabled {
		return nil, errors.New("cannot enable both GDRIVE_ENABLED and RCLONE_ENABLED at the same time")
	}
	if cfg.RcloneEnabled {
		if !strings.Contains(cfg.RcloneRemote, ":") {
			return nil, fmt.Errorf("invalid RCLONE_REMOTE %q: must include ':' (e.g. gdrive:RemoteControlMessaging)", cfg.RcloneRemote)
		}
		if cfg.RcloneConfigFile == "" {
			return nil, errors.New("when RCLONE_ENABLED=true, RCLONE_CONFIG_FILE must not be empty")
		}
	}

	return cfg, nil
}

// EnsureDirs creates the messaging directory hierarchy if it does not exist.
func (c *Config) EnsureDirs() error {
	for _, dir := range []string{c.MessagingDir, c.InboxDir, c.ProcessingDir, c.CompletedDir, c.ArchiveDir, c.ArtifactsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create directory %q: %w", dir, err)
		}
	}
	return nil
}

// ResolveScriptType resolves the effective script type for the current OS,
// honoring an optional per-job override.
func (c *Config) ResolveScriptType(override string) (string, error) {
	return ResolveScriptTypeForOS(c.ScriptType, override, runtime.GOOS)
}

// ResolveScriptTypeForOS resolves the script type for the given target OS.
func ResolveScriptTypeForOS(defaultType, override, goos string) (string, error) {
	chosen := strings.ToLower(strings.TrimSpace(override))
	if chosen == "" {
		chosen = strings.ToLower(strings.TrimSpace(defaultType))
	}
	if chosen == "" || chosen == "auto" {
		if goos == "windows" {
			return "ps1", nil
		}
		return "sh", nil
	}

	switch chosen {
	case "ps1":
		if goos != "windows" {
			return "", fmt.Errorf("script type %q is not supported on %s", chosen, goos)
		}
		return "ps1", nil
	case "bat":
		if goos != "windows" {
			return "", fmt.Errorf("script type %q is not supported on %s", chosen, goos)
		}
		return "bat", nil
	case "sh":
		if goos == "windows" {
			return "", fmt.Errorf("script type %q is not supported on %s", chosen, goos)
		}
		return "sh", nil
	default:
		return "", fmt.Errorf("unsupported script type %q: must be auto, ps1, bat, or sh", chosen)
	}
}

func locateEnvFile(explicitPath string) (string, string, error) {
	if explicitPath != "" {
		abs, err := filepath.Abs(explicitPath)
		if err != nil {
			return "", "", fmt.Errorf("resolve env path %q: %w", explicitPath, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return "", "", fmt.Errorf("stat env file %q: %w", abs, err)
		}
		if info.IsDir() {
			return "", "", fmt.Errorf("env path %q is a directory", abs)
		}
		return abs, filepath.Dir(abs), nil
	}

	cwd, cwdErr := os.Getwd()
	exePath, exeErr := os.Executable()

	candidates := make([]string, 0, 2)
	if exeErr == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exePath), ".env"))
	}
	if cwdErr == nil {
		candidates = append(candidates, filepath.Join(cwd, ".env"))
	}

	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			abs, absErr := filepath.Abs(candidate)
			if absErr == nil {
				return abs, filepath.Dir(abs), nil
			}
			return candidate, filepath.Dir(candidate), nil
		}
	}

	if cwdErr == nil {
		return "", cwd, nil
	}
	if exeErr == nil {
		return "", filepath.Dir(exePath), nil
	}
	return "", ".", nil
}

func resolvePath(baseDir, raw string) string {
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw)
	}
	return filepath.Clean(filepath.Join(baseDir, raw))
}

func parsePositiveDuration(name, raw string) (time.Duration, error) {
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid %s %q: must be a positive duration (e.g. 1s, 60s)", name, raw)
	}
	return d, nil
}

func parseNonNegativeDuration(name, raw string) (time.Duration, error) {
	if raw == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid %s %q: must be >= 0 (e.g. 0, 30s)", name, raw)
	}
	return d, nil
}
