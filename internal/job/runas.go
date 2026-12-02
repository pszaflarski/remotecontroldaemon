package job

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"

	"remote-control-daemon/internal/config"
)

type runAsOptions struct {
	JobID       string
	TargetUser  string
	DefaultUser string
	ScriptPath  string
	ScriptType  string
	ShellPath   string
	Cfg         *config.Config
	LogWriter   *PartLogWriter
	OnPID       func(int)
}

type runAsResult struct {
	ResolvedUser      string
	Mode              string
	ExitCode          int
	ArtifactsDir      string
	Cleanup           func()
	Err               error
	UseCurrentProcess bool
}

// normalizeUserMatch compares a requested target username against a candidate account
// name (case-insensitive), matching either exact DOMAIN\user or bare username when
// the target omits a domain prefix (or uses .\, local syntax).
func normalizeUserMatch(target, candidate string) bool {
	t := strings.ToLower(strings.TrimSpace(target))
	c := strings.ToLower(strings.TrimSpace(candidate))
	if t == "" || c == "" {
		return false
	}
	if t == c {
		return true
	}

	tBare := t
	tHasDomain := false
	if idx := strings.LastIndexAny(t, `\/`); idx >= 0 {
		prefix := t[:idx]
		tBare = t[idx+1:]
		if prefix != "." && prefix != "" {
			tHasDomain = true
		}
	}

	cBare := c
	if idx := strings.LastIndexAny(c, `\/`); idx >= 0 {
		cBare = c[idx+1:]
	}

	if !tHasDomain {
		return tBare == cBare
	}
	return false
}

// isSystemAccount reports whether username refers to a Windows built-in/machine
// service account (SYSTEM, NT AUTHORITY\SYSTEM, DOMAIN\HOST$) or Unix root.
func isSystemAccount(username string) bool {
	u := strings.ToLower(strings.TrimSpace(username))
	if u == "" {
		return false
	}
	switch u {
	case "system", `nt authority\system`, "localsystem", "localservice", "networkservice", "root":
		return true
	default:
		return strings.HasSuffix(u, `\system`) ||
			strings.HasSuffix(u, `\localservice`) ||
			strings.HasSuffix(u, `\networkservice`) ||
			strings.HasSuffix(u, "$")
	}
}

// isSystemUser reports whether u is a built-in service/machine/root account,
// checking Windows service SIDs and Unix UID 0 in addition to username patterns.
func isSystemUser(u *user.User) bool {
	if u == nil {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(u.Uid)) {
	case "0", "S-1-5-18", "S-1-5-19", "S-1-5-20":
		return true
	}
	return isSystemAccount(u.Username)
}

func safeExecuteRunAsUser(ctx context.Context, opts runAsOptions) (res runAsResult) {
	defer func() {
		if r := recover(); r != nil {
			res = runAsResult{
				ExitCode: -1,
				Err:      fmt.Errorf("run_as_user panic: %v", r),
			}
		}
	}()
	return executeRunAsUser(ctx, opts)
}

func defaultNonInteractiveEnv() map[string]string {
	return map[string]string{
		"GCM_INTERACTIVE":     "never",
		"GIT_TERMINAL_PROMPT": "0",
	}
}

func buildJobEnvMap(jobID, jobArtifactsDir string, cfg *config.Config) map[string]string {
	m := map[string]string{
		"RC_JOB_ID":        jobID,
		"RC_ARTIFACTS_DIR": jobArtifactsDir,
	}
	if cfg != nil {
		if cfg.ComputerName != "" {
			m["RC_COMPUTER_NAME"] = cfg.ComputerName
		}
		if cfg.EnvFilePath != "" {
			m["RC_ENV_FILE"] = cfg.EnvFilePath
		}
	}
	if exePath, err := os.Executable(); err == nil && exePath != "" {
		m["RC_DAEMON_BIN"] = exePath
	}
	return m
}

// mergeEnv updates base environment entries with overrides (always applied) and
// defaults (applied only when no entry for that key exists in base or overrides).
func mergeEnv(base []string, overrides, defaults map[string]string, caseInsensitive bool) []string {
	normKey := func(k string) string {
		if caseInsensitive {
			return strings.ToUpper(k)
		}
		return k
	}

	overNorm := make(map[string]struct {
		key string
		val string
	}, len(overrides))
	for k, v := range overrides {
		overNorm[normKey(k)] = struct {
			key string
			val string
		}{key: k, val: v}
	}

	seen := make(map[string]bool, len(base)+len(overrides)+len(defaults))
	out := make([]string, 0, len(base)+len(overrides)+len(defaults))

	for _, entry := range base {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			out = append(out, entry)
			continue
		}
		k := entry[:eq]
		nk := normKey(k)
		if ov, ok := overNorm[nk]; ok {
			if !seen[nk] {
				out = append(out, ov.key+"="+ov.val)
				seen[nk] = true
			}
			continue
		}
		if !seen[nk] {
			out = append(out, entry)
			seen[nk] = true
		}
	}

	for nk, ov := range overNorm {
		if !seen[nk] {
			out = append(out, ov.key+"="+ov.val)
			seen[nk] = true
		}
	}

	for k, v := range defaults {
		nk := normKey(k)
		if !seen[nk] {
			out = append(out, k+"="+v)
			seen[nk] = true
		}
	}

	return out
}

func envCaseInsensitive() bool {
	return runtime.GOOS == "windows"
}

func copyFileWithPerm(src, dst string, perm os.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read %q: %w", src, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("mkdir %q: %w", filepath.Dir(dst), err)
	}
	if err := os.WriteFile(dst, data, perm); err != nil {
		return fmt.Errorf("write %q: %w", dst, err)
	}
	return nil
}
