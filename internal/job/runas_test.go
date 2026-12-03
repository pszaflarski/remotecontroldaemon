package job

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestNormalizeUserMatchAndSystemAccount(t *testing.T) {
	cases := []struct {
		target    string
		candidate string
		want      bool
	}{
		{"peter", `BOSGAME\peter`, true},
		{"PETER", `BOSGAME\peter`, true},
		{`.\peter`, `BOSGAME\peter`, true},
		{`BOSGAME\peter`, `bosgame\PETER`, true},
		{`OTHER\peter`, `BOSGAME\peter`, false},
		{"alice", `BOSGAME\peter`, false},
		{"", `BOSGAME\peter`, false},
		{"peter", "", false},
	}
	for _, tc := range cases {
		if got := normalizeUserMatch(tc.target, tc.candidate); got != tc.want {
			t.Errorf("normalizeUserMatch(%q, %q) = %v, want %v", tc.target, tc.candidate, got, tc.want)
		}
	}

	sysCases := []struct {
		user string
		want bool
	}{
		{"SYSTEM", true},
		{`NT AUTHORITY\SYSTEM`, true},
		{"LocalSystem", true},
		{"LocalService", true},
		{"NetworkService", true},
		{`WORKGROUP\PFS-CA-NB123$`, true},
		{`DOMAIN\SERVER$`, true},
		{"root", true},
		{`BOSGAME\peter`, false},
		{"alice", false},
	}
	for _, tc := range sysCases {
		if got := isSystemAccount(tc.user); got != tc.want {
			t.Errorf("isSystemAccount(%q) = %v, want %v", tc.user, got, tc.want)
		}
	}

	userCases := []struct {
		u    *user.User
		want bool
	}{
		{&user.User{Uid: "S-1-5-18", Username: `WORKGROUP\PFS-CA-NB123$`}, true},
		{&user.User{Uid: "S-1-5-19", Username: `NT AUTHORITY\LOCAL SERVICE`}, true},
		{&user.User{Uid: "S-1-5-20", Username: `NT AUTHORITY\NETWORK SERVICE`}, true},
		{&user.User{Uid: "0", Username: "root"}, true},
		{&user.User{Uid: "S-1-5-21-123-456-789-1001", Username: `LYNXDEV\peter.szaflarski`}, false},
		{&user.User{Uid: "1000", Username: "peter"}, false},
	}
	for _, tc := range userCases {
		if got := isSystemUser(tc.u); got != tc.want {
			t.Errorf("isSystemUser(%+v) = %v, want %v", tc.u, got, tc.want)
		}
	}
}

func TestMergeEnv(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"gcm_interactive=gui",
		"EXISTING=keep",
	}
	overrides := map[string]string{
		"RC_JOB_ID": "20261202T120000Z",
	}
	defaults := map[string]string{
		"GCM_INTERACTIVE":     "never",
		"GIT_TERMINAL_PROMPT": "0",
	}

	// Case-insensitive: existing gcm_interactive=gui is preserved and default GCM_INTERACTIVE is skipped.
	ci := mergeEnv(base, overrides, defaults, true)
	joinedCI := strings.Join(ci, "\n")
	if !strings.Contains(joinedCI, "RC_JOB_ID=20261202T120000Z") {
		t.Fatalf("missing RC_JOB_ID override in %v", ci)
	}
	if !strings.Contains(joinedCI, "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("missing GIT_TERMINAL_PROMPT default in %v", ci)
	}
	if strings.Contains(joinedCI, "GCM_INTERACTIVE=never") {
		t.Fatalf("default should not override existing gcm_interactive=gui when case-insensitive: %v", ci)
	}

	// Overrides replace matching case-insensitive keys.
	overReplaced := mergeEnv([]string{"rc_job_id=old"}, overrides, defaults, true)
	if len(overReplaced) < 2 || overReplaced[0] != "RC_JOB_ID=20261202T120000Z" {
		t.Fatalf("expected RC_JOB_ID override replacement, got %v", overReplaced)
	}
}

func TestInputYAMLRunAsUser(t *testing.T) {
	raw := []byte("command: echo ok\nrun_as_user: auto\n")
	var in InputYAML
	if err := yaml.Unmarshal(raw, &in); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if in.RunAsUser != "auto" {
		t.Fatalf("RunAsUser = %q, want auto", in.RunAsUser)
	}
}

func TestRunnerRunAsCurrentUser(t *testing.T) {
	cur, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current: %v", err)
	}
	if isSystemAccount(cur.Username) {
		t.Skip("skipping current-user short-circuit test under SYSTEM/root")
	}

	scriptType := "sh"
	cmdBody := "printf 'hello_runas\n'; printf 'art' > \"$RC_ARTIFACTS_DIR/note.txt\"; printf 'gcm=%s git=%s\n' \"$GCM_INTERACTIVE\" \"$GIT_TERMINAL_PROMPT\""
	if runtime.GOOS == "windows" {
		scriptType = "ps1"
		cmdBody = "Write-Output 'hello_runas'\nSet-Content -Path \"$env:RC_ARTIFACTS_DIR\\note.txt\" -Value 'art'\nWrite-Output \"gcm=$env:GCM_INTERACTIVE git=$env:GIT_TERMINAL_PROMPT\""
	}

	for _, reqUser := range []string{"auto", cur.Username} {
		cfg := newTestConfig(t, scriptType)
		idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
		runner := NewRunner(cfg, idGen, discardLogger())

		jobID := idGen.Next()
		origName := "runas_current.yaml"
		archivedPath := filepath.Join(cfg.ArchiveDir, jobID+"_"+origName)
		yamlBody, _ := yaml.Marshal(InputYAML{
			Command:   cmdBody,
			RunAsUser: reqUser,
		})
		if err := os.WriteFile(archivedPath, yamlBody, 0o600); err != nil {
			t.Fatalf("write archived input: %v", err)
		}

		runner.ExecuteClaimedFile(context.Background(), jobID, origName, archivedPath)

		compYAMLPath := filepath.Join(cfg.CompletedDir, jobID+"_input.yaml")
		rawMeta, err := os.ReadFile(compYAMLPath)
		if err != nil {
			t.Fatalf("read completed yaml: %v", err)
		}
		var meta ProcessingYAML
		if err := yaml.Unmarshal(rawMeta, &meta); err != nil {
			t.Fatalf("unmarshal completed yaml: %v", err)
		}
		if meta.Status != "succeeded" {
			t.Fatalf("run_as_user=%q status=%q err=%q", reqUser, meta.Status, meta.Error)
		}
		if meta.RunAsMode != "current" {
			t.Fatalf("RunAsMode = %q, want current", meta.RunAsMode)
		}
		if !normalizeUserMatch(cur.Username, meta.RunAsUser) {
			t.Fatalf("RunAsUser = %q, want match for %q", meta.RunAsUser, cur.Username)
		}
		if len(meta.Artifacts) != 1 || meta.Artifacts[0] != jobID+"_note.txt" {
			t.Fatalf("Artifacts = %v, want [%s_note.txt]", meta.Artifacts, jobID)
		}

		logRaw, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_output.log"))
		if err != nil {
			t.Fatalf("read output log: %v", err)
		}
		logStr := string(logRaw)
		if !strings.Contains(logStr, "hello_runas") {
			t.Fatalf("expected hello_runas in log:\n%s", logStr)
		}
		if !strings.Contains(logStr, "gcm=never git=0") {
			t.Fatalf("expected non-interactive git defaults in log:\n%s", logStr)
		}
	}
}

func TestRunnerForceRunAsUser(t *testing.T) {
	scriptType := "sh"
	cmdBody := "echo ok\n"
	if runtime.GOOS == "windows" {
		scriptType = "ps1"
		cmdBody = "Write-Output 'ok'\n"
	}

	// Privileged target accounts must be rejected when ForceRunAsUser=true.
	for _, privUser := range []string{"SYSTEM", "root", `NT AUTHORITY\SYSTEM`} {
		cfg := newTestConfig(t, scriptType)
		cfg.ForceRunAsUser = true
		idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
		runner := NewRunner(cfg, idGen, discardLogger())

		jobID := idGen.Next()
		origName := "blocked_priv.yaml"
		archivedPath := filepath.Join(cfg.ArchiveDir, jobID+"_"+origName)
		yamlBody, _ := yaml.Marshal(InputYAML{
			Command:   cmdBody,
			RunAsUser: privUser,
		})
		if err := os.WriteFile(archivedPath, yamlBody, 0o600); err != nil {
			t.Fatalf("write archived input: %v", err)
		}

		runner.ExecuteClaimedFile(context.Background(), jobID, origName, archivedPath)

		rawMeta, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_input.yaml"))
		if err != nil {
			t.Fatalf("read completed yaml: %v", err)
		}
		var meta ProcessingYAML
		if err := yaml.Unmarshal(rawMeta, &meta); err != nil {
			t.Fatalf("unmarshal completed yaml: %v", err)
		}
		if meta.Status != "failed" || !strings.Contains(meta.Error, "FORCE_RUN_AS_USER=true forbids") {
			t.Fatalf("privUser=%q meta = %+v, want failed with FORCE_RUN_AS_USER forbids", privUser, meta)
		}
	}

	// Privileged DefaultRunAsUser must be rejected when ForceRunAsUser=true and run_as_user is omitted.
	{
		cfg := newTestConfig(t, scriptType)
		cfg.ForceRunAsUser = true
		cfg.DefaultRunAsUser = "root"
		idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
		runner := NewRunner(cfg, idGen, discardLogger())

		jobID := idGen.Next()
		origName := "blocked_default_priv.yaml"
		archivedPath := filepath.Join(cfg.ArchiveDir, jobID+"_"+origName)
		yamlBody, _ := yaml.Marshal(InputYAML{Command: cmdBody})
		if err := os.WriteFile(archivedPath, yamlBody, 0o600); err != nil {
			t.Fatalf("write archived input: %v", err)
		}

		runner.ExecuteClaimedFile(context.Background(), jobID, origName, archivedPath)

		rawMeta, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_input.yaml"))
		if err != nil {
			t.Fatalf("read completed yaml: %v", err)
		}
		var meta ProcessingYAML
		if err := yaml.Unmarshal(rawMeta, &meta); err != nil {
			t.Fatalf("unmarshal completed yaml: %v", err)
		}
		if meta.Status != "failed" || !strings.Contains(meta.Error, "FORCE_RUN_AS_USER=true forbids") {
			t.Fatalf("default root meta = %+v, want failed with FORCE_RUN_AS_USER forbids", meta)
		}
	}

	// When ForceRunAsUser=true and run_as_user is omitted, run under non-system user automatically.
	cur, err := user.Current()
	if err == nil && !isSystemUser(cur) {
		cfg := newTestConfig(t, scriptType)
		cfg.ForceRunAsUser = true
		idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
		runner := NewRunner(cfg, idGen, discardLogger())

		jobID := idGen.Next()
		origName := "forced_auto.yaml"
		archivedPath := filepath.Join(cfg.ArchiveDir, jobID+"_"+origName)
		yamlBody, _ := yaml.Marshal(InputYAML{Command: cmdBody})
		if err := os.WriteFile(archivedPath, yamlBody, 0o600); err != nil {
			t.Fatalf("write archived input: %v", err)
		}

		runner.ExecuteClaimedFile(context.Background(), jobID, origName, archivedPath)

		rawMeta, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_input.yaml"))
		if err != nil {
			t.Fatalf("read completed yaml: %v", err)
		}
		var meta ProcessingYAML
		if err := yaml.Unmarshal(rawMeta, &meta); err != nil {
			t.Fatalf("unmarshal completed yaml: %v", err)
		}
		if meta.Status != "succeeded" || meta.RunAsMode != "current" || !normalizeUserMatch(cur.Username, meta.RunAsUser) {
			t.Fatalf("expected forced run_as_user to succeed as %q, got %+v", cur.Username, meta)
		}
	}
}
