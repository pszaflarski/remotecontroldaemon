package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadFromEnvFileAndRelativePaths(t *testing.T) {
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, ".env")
	content := "" +
		"MESSAGING_DIR=custom_msg\n" +
		"SCRIPT_TYPE=bat\n" +
		"SHELL_PATH=cmd.exe\n" +
		"POLL_INTERVAL=2s\n" +
		"LOG_ROTATION_INTERVAL=45s\n" +
		"LOG_FLUSH_INTERVAL=3s\n" +
		"MAX_CONCURRENT_JOBS=4\n" +
		"DEFAULT_JOB_TIMEOUT=15s\n" +
		"SHUTDOWN_GRACE_PERIOD=10s\n" +
		"DAEMON_LOG_FILE=logs/daemon.log\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}

	cfg, err := Load(envPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	wantMsg := filepath.Join(tmp, "custom_msg")
	if cfg.MessagingDir != wantMsg {
		t.Fatalf("MessagingDir = %q, want %q", cfg.MessagingDir, wantMsg)
	}
	if cfg.InboxDir != filepath.Join(wantMsg, "inbox") {
		t.Fatalf("InboxDir = %q", cfg.InboxDir)
	}
	if cfg.DaemonLogFile != filepath.Join(tmp, "logs", "daemon.log") {
		t.Fatalf("DaemonLogFile = %q", cfg.DaemonLogFile)
	}
	if cfg.ScriptType != "bat" || cfg.ShellPath != "cmd.exe" {
		t.Fatalf("unexpected script/shell: %q / %q", cfg.ScriptType, cfg.ShellPath)
	}
	if cfg.PollInterval != 2*time.Second || cfg.LogRotationInterval != 45*time.Second || cfg.LogFlushInterval != 3*time.Second {
		t.Fatalf("unexpected intervals: poll=%v rot=%v flush=%v", cfg.PollInterval, cfg.LogRotationInterval, cfg.LogFlushInterval)
	}
	if cfg.MaxConcurrentJobs != 4 || cfg.DefaultJobTimeout != 15*time.Second || cfg.ShutdownGracePeriod != 10*time.Second {
		t.Fatalf("unexpected limits: max=%d timeout=%v grace=%v", cfg.MaxConcurrentJobs, cfg.DefaultJobTimeout, cfg.ShutdownGracePeriod)
	}
}

func TestLoadOSEnvOverridesDotEnv(t *testing.T) {
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, ".env")
	if err := os.WriteFile(envPath, []byte("MAX_CONCURRENT_JOBS=2\nSCRIPT_TYPE=ps1\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}

	t.Setenv("MAX_CONCURRENT_JOBS", "8")
	t.Setenv("SCRIPT_TYPE", "bat")

	cfg, err := Load(envPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.MaxConcurrentJobs != 8 {
		t.Fatalf("MaxConcurrentJobs = %d, want 8", cfg.MaxConcurrentJobs)
	}
	if cfg.ScriptType != "bat" {
		t.Fatalf("ScriptType = %q, want bat", cfg.ScriptType)
	}
}

func TestLoadMissingExplicitEnvErrors(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "missing.env"))
	if err == nil {
		t.Fatal("expected error for missing explicit env path")
	}
}

func TestLoadValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"invalid script type", "SCRIPT_TYPE=zsh\n"},
		{"non-positive poll", "POLL_INTERVAL=0s\n"},
		{"negative rotation", "LOG_ROTATION_INTERVAL=-5s\n"},
		{"non-positive flush", "LOG_FLUSH_INTERVAL=0\n"},
		{"negative concurrency", "MAX_CONCURRENT_JOBS=-1\n"},
		{"negative timeout", "DEFAULT_JOB_TIMEOUT=-1s\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			envPath := filepath.Join(t.TempDir(), ".env")
			if err := os.WriteFile(envPath, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write env: %v", err)
			}
			if _, err := Load(envPath); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestResolveScriptTypeForOS(t *testing.T) {
	if got, err := ResolveScriptTypeForOS("auto", "", "windows"); err != nil || got != "ps1" {
		t.Fatalf("windows auto = %q, %v", got, err)
	}
	if got, err := ResolveScriptTypeForOS("auto", "", "linux"); err != nil || got != "sh" {
		t.Fatalf("linux auto = %q, %v", got, err)
	}
	if got, err := ResolveScriptTypeForOS("ps1", "bat", "windows"); err != nil || got != "bat" {
		t.Fatalf("windows override bat = %q, %v", got, err)
	}
	if _, err := ResolveScriptTypeForOS("auto", "bat", "linux"); err == nil {
		t.Fatal("expected error for bat on linux")
	}
	if _, err := ResolveScriptTypeForOS("auto", "sh", "windows"); err == nil {
		t.Fatal("expected error for sh on windows")
	}
}

func TestLoadHardeningAndGDriveSettings(t *testing.T) {
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, ".env")
	content := "" +
		"INBOX_SETTLE_DELAY=3s\n" +
		"FILE_OP_MAX_RETRIES=7\n" +
		"FILE_OP_RETRY_BACKOFF=250ms\n" +
		"GDRIVE_ENABLED=true\n" +
		"GDRIVE_CREDENTIALS_FILE=secrets/creds.json\n" +
		"GDRIVE_TOKEN_FILE=secrets/token.json\n" +
		"GDRIVE_FOLDER_ID=folder123\n" +
		"GDRIVE_FOLDER_NAME=CustomFolder\n" +
		"GDRIVE_POLL_INTERVAL=12s\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}

	cfg, err := Load(envPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.InboxSettleDelay != 3*time.Second {
		t.Fatalf("InboxSettleDelay = %v, want 3s", cfg.InboxSettleDelay)
	}
	if cfg.FileOpMaxRetries != 7 || cfg.FileOpRetryBackoff != 250*time.Millisecond {
		t.Fatalf("retry config = (%d, %v)", cfg.FileOpMaxRetries, cfg.FileOpRetryBackoff)
	}
	if !cfg.GDriveEnabled {
		t.Fatal("expected GDriveEnabled=true")
	}
	if cfg.GDriveCredentialsFile != filepath.Join(tmp, "secrets", "creds.json") {
		t.Fatalf("GDriveCredentialsFile = %q", cfg.GDriveCredentialsFile)
	}
	if cfg.GDriveTokenFile != filepath.Join(tmp, "secrets", "token.json") {
		t.Fatalf("GDriveTokenFile = %q", cfg.GDriveTokenFile)
	}
	if cfg.GDriveFolderID != "folder123" || cfg.GDriveFolderName != "CustomFolder" {
		t.Fatalf("folder = (%q, %q)", cfg.GDriveFolderID, cfg.GDriveFolderName)
	}
	if cfg.GDrivePollInterval != 12*time.Second {
		t.Fatalf("GDrivePollInterval = %v", cfg.GDrivePollInterval)
	}
}

func TestLoadGDriveValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"negative settle", "INBOX_SETTLE_DELAY=-1s\n"},
		{"negative retries", "FILE_OP_MAX_RETRIES=-1\n"},
		{"zero backoff when retries enabled", "FILE_OP_MAX_RETRIES=3\nFILE_OP_RETRY_BACKOFF=0s\n"},
		{"invalid gdrive enabled", "GDRIVE_ENABLED=maybe\n"},
		{"non-positive gdrive poll", "GDRIVE_POLL_INTERVAL=0s\n"},
		{"gdrive enabled without folder", "GDRIVE_ENABLED=true\nGDRIVE_FOLDER_ID=\nGDRIVE_FOLDER_NAME=\n"},
		{"invalid rclone enabled", "RCLONE_ENABLED=nope\n"},
		{"non-positive rclone poll", "RCLONE_POLL_INTERVAL=0s\n"},
		{"both gdrive and rclone enabled", "GDRIVE_ENABLED=true\nRCLONE_ENABLED=true\n"},
		{"rclone remote missing colon", "RCLONE_ENABLED=true\nRCLONE_REMOTE=RemoteControlMessaging\n"},
		{"rclone missing config file", "RCLONE_ENABLED=true\nRCLONE_CONFIG_FILE=\n"},
		{"computer name with slash", "COMPUTER_NAME=foo/bar\n"},
		{"computer name with dotdot", "COMPUTER_NAME=..\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			envPath := filepath.Join(t.TempDir(), ".env")
			if err := os.WriteFile(envPath, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write env: %v", err)
			}
			if _, err := Load(envPath); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestLoadRcloneSettings(t *testing.T) {
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, ".env")
	content := "" +
		"RCLONE_ENABLED=true\n" +
		"RCLONE_BIN=tools/rclone.exe\n" +
		"RCLONE_CONFIG_FILE=secrets/rclone.conf\n" +
		"RCLONE_REMOTE=gdrive:RemoteControlMessaging/\n" +
		"RCLONE_POLL_INTERVAL=9s\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}

	cfg, err := Load(envPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !cfg.RcloneEnabled {
		t.Fatal("expected RcloneEnabled=true")
	}
	if cfg.RcloneBin != filepath.Join(tmp, "tools", "rclone.exe") {
		t.Fatalf("RcloneBin = %q", cfg.RcloneBin)
	}
	if cfg.RcloneConfigFile != filepath.Join(tmp, "secrets", "rclone.conf") {
		t.Fatalf("RcloneConfigFile = %q", cfg.RcloneConfigFile)
	}
	if cfg.RcloneRemote != "gdrive:RemoteControlMessaging" {
		t.Fatalf("RcloneRemote = %q", cfg.RcloneRemote)
	}
	if cfg.RclonePollInterval != 9*time.Second {
		t.Fatalf("RclonePollInterval = %v", cfg.RclonePollInterval)
	}
}

func TestLoadComputerName(t *testing.T) {
	tmp := t.TempDir()
	envExplicit := filepath.Join(tmp, "explicit.env")
	if err := os.WriteFile(envExplicit, []byte("COMPUTER_NAME=win-workstation\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	cfg, err := Load(envExplicit)
	if err != nil {
		t.Fatalf("Load explicit: %v", err)
	}
	if cfg.ComputerName != "win-workstation" {
		t.Fatalf("ComputerName = %q, want win-workstation", cfg.ComputerName)
	}

	envAuto := filepath.Join(tmp, "auto.env")
	if err := os.WriteFile(envAuto, []byte("COMPUTER_NAME=auto\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	cfgAuto, err := Load(envAuto)
	if err != nil {
		t.Fatalf("Load auto: %v", err)
	}
	if cfgAuto.ComputerName == "" || cfgAuto.ComputerName != strings.ToLower(cfgAuto.ComputerName) {
		t.Fatalf("expected non-empty lowercased hostname, got %q", cfgAuto.ComputerName)
	}
}

func TestLoadDefaultRunAsUser(t *testing.T) {
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, ".env")
	if err := os.WriteFile(envPath, []byte("DEFAULT_RUN_AS_USER=BOSGAME\\peter\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}

	cfg, err := Load(envPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DefaultRunAsUser != `BOSGAME\peter` {
		t.Fatalf("DefaultRunAsUser = %q, want %q", cfg.DefaultRunAsUser, `BOSGAME\peter`)
	}

	t.Setenv("DEFAULT_RUN_AS_USER", `BOSGAME\alice`)
	cfgOverride, err := Load(envPath)
	if err != nil {
		t.Fatalf("Load with OS override: %v", err)
	}
	if cfgOverride.DefaultRunAsUser != `BOSGAME\alice` {
		t.Fatalf("DefaultRunAsUser = %q, want %q", cfgOverride.DefaultRunAsUser, `BOSGAME\alice`)
	}
}

func TestLoadDefaultPersona(t *testing.T) {
	tmp := t.TempDir()
	envDefault := filepath.Join(tmp, "default.env")
	if err := os.WriteFile(envDefault, []byte("COMPUTER_NAME=pc1\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	cfgDefault, err := Load(envDefault)
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfgDefault.DefaultPersona != "auto" {
		t.Fatalf("DefaultPersona = %q, want auto", cfgDefault.DefaultPersona)
	}

	for _, val := range []string{"auto", "tech-support", "coding-agent", "TECH-SUPPORT"} {
		envPath := filepath.Join(tmp, val+".env")
		if err := os.WriteFile(envPath, []byte("DEFAULT_PERSONA="+val+"\n"), 0o600); err != nil {
			t.Fatalf("write env: %v", err)
		}
		cfg, err := Load(envPath)
		if err != nil {
			t.Fatalf("Load(%s): %v", val, err)
		}
		if cfg.DefaultPersona != strings.ToLower(val) {
			t.Fatalf("DefaultPersona = %q, want %q", cfg.DefaultPersona, strings.ToLower(val))
		}
	}

	envInvalid := filepath.Join(tmp, "invalid.env")
	if err := os.WriteFile(envInvalid, []byte("DEFAULT_PERSONA=pirate\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	if _, err := Load(envInvalid); err == nil {
		t.Fatal("expected error for invalid DEFAULT_PERSONA")
	}
}

func TestLoadForceRunAsUserAndServiceUser(t *testing.T) {
	tmp := t.TempDir()
	envDefault := filepath.Join(tmp, "default.env")
	if err := os.WriteFile(envDefault, []byte("COMPUTER_NAME=pc1\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	cfgDefault, err := Load(envDefault)
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfgDefault.ForceRunAsUser {
		t.Fatal("expected ForceRunAsUser=false by default")
	}
	if cfgDefault.ServiceUser != "" {
		t.Fatalf("ServiceUser = %q, want empty", cfgDefault.ServiceUser)
	}

	envEnabled := filepath.Join(tmp, "enabled.env")
	if err := os.WriteFile(envEnabled, []byte("FORCE_RUN_AS_USER=true\nSERVICE_USER=peter\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	cfgEnabled, err := Load(envEnabled)
	if err != nil {
		t.Fatalf("Load enabled: %v", err)
	}
	if !cfgEnabled.ForceRunAsUser {
		t.Fatal("expected ForceRunAsUser=true")
	}
	if cfgEnabled.ServiceUser != "peter" {
		t.Fatalf("ServiceUser = %q, want peter", cfgEnabled.ServiceUser)
	}

	envInvalid := filepath.Join(tmp, "invalid.env")
	if err := os.WriteFile(envInvalid, []byte("FORCE_RUN_AS_USER=maybe\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	if _, err := Load(envInvalid); err == nil {
		t.Fatal("expected error for invalid FORCE_RUN_AS_USER")
	}
}
