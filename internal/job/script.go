package job

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// GenerateScript creates the wrapper script at scriptPath for the given scriptType
// (ps1, bat, or sh), embedding the command verbatim with error/exit propagation.
func GenerateScript(scriptPath, scriptType, command, workingDir, shellPathOverride string) error {
	var content string
	perm := os.FileMode(0o600)

	switch scriptType {
	case "ps1":
		content = buildPS1Script(command, workingDir)
	case "bat":
		content = buildBatScript(command, workingDir)
	case "sh":
		content = buildSHScript(command, workingDir, shellPathOverride)
		perm = 0o700
	default:
		return fmt.Errorf("unsupported script type %q", scriptType)
	}

	tmpPath := scriptPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("open temp script %q: %w", tmpPath, err)
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp script %q: %w", tmpPath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp script %q: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp script %q: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, scriptPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename temp script %q -> %q: %w", tmpPath, scriptPath, err)
	}
	if err := os.Chmod(scriptPath, perm); err != nil {
		return fmt.Errorf("chmod script %q: %w", scriptPath, err)
	}
	return nil
}

// ResolveShellCommand resolves the executable and argument list for running
// scriptPath with scriptType without constructing a full *exec.Cmd.
func ResolveShellCommand(scriptPath, scriptType, shellPathOverride string) (string, []string, error) {
	shell := strings.TrimSpace(shellPathOverride)

	switch scriptType {
	case "ps1":
		if shell == "" {
			if p, err := exec.LookPath("pwsh"); err == nil {
				shell = p
			} else {
				shell = "powershell.exe"
			}
		}
		return shell, []string{
			"-NoLogo",
			"-NoProfile",
			"-NonInteractive",
			"-ExecutionPolicy", "Bypass",
			"-File", scriptPath,
		}, nil

	case "bat":
		if shell == "" {
			shell = "cmd.exe"
		}
		return shell, []string{"/d", "/c", scriptPath}, nil

	case "sh":
		if shell == "" {
			if p, err := exec.LookPath("bash"); err == nil {
				shell = p
			} else {
				shell = "/bin/sh"
			}
		}
		return shell, []string{scriptPath}, nil

	default:
		return "", nil, fmt.Errorf("unsupported script type %q", scriptType)
	}
}

// BuildExecCommand creates an *exec.Cmd configured to run scriptPath using the
// appropriate shell for scriptType.
func BuildExecCommand(ctx context.Context, scriptPath, scriptType, shellPathOverride string) (*exec.Cmd, error) {
	shell, args, err := ResolveShellCommand(scriptPath, scriptType, shellPathOverride)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, shell, args...)
	configureCmd(cmd)
	return cmd, nil
}

func buildPS1Script(command, workingDir string) string {
	var b strings.Builder
	// Write UTF-8 BOM so both Windows PowerShell 5.1 and PowerShell 7 read UTF-8 reliably.
	b.WriteString("\uFEFF")
	b.WriteString("$ErrorActionPreference = 'Stop'\r\n")
	b.WriteString("[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)\r\n")
	b.WriteString("$OutputEncoding = [System.Text.UTF8Encoding]::new($false)\r\n")
	if strings.TrimSpace(workingDir) != "" {
		escaped := strings.ReplaceAll(strings.TrimSpace(workingDir), "'", "''")
		b.WriteString(fmt.Sprintf("Set-Location -LiteralPath '%s'\r\n", escaped))
	}
	b.WriteString("$global:LASTEXITCODE = 0\r\n")
	b.WriteString("try {\r\n")
	b.WriteString(normalizeCRLF(command))
	b.WriteString("\r\n")
	b.WriteString("    if ($null -ne $LASTEXITCODE -and $LASTEXITCODE -ne 0) {\r\n")
	b.WriteString("        exit $LASTEXITCODE\r\n")
	b.WriteString("    }\r\n")
	b.WriteString("    exit 0\r\n")
	b.WriteString("} catch {\r\n")
	b.WriteString("    [Console]::Error.WriteLine(($_ | Out-String))\r\n")
	b.WriteString("    if ($_.ScriptStackTrace) {\r\n")
	b.WriteString("        [Console]::Error.WriteLine($_.ScriptStackTrace)\r\n")
	b.WriteString("    }\r\n")
	b.WriteString("    if ($null -ne $LASTEXITCODE -and $LASTEXITCODE -ne 0) {\r\n")
	b.WriteString("        exit $LASTEXITCODE\r\n")
	b.WriteString("    }\r\n")
	b.WriteString("    exit 1\r\n")
	b.WriteString("}\r\n")
	return b.String()
}

func buildBatScript(command, workingDir string) string {
	var b strings.Builder
	b.WriteString("@echo off\r\n")
	b.WriteString("setlocal EnableExtensions\r\n")
	b.WriteString("chcp 65001 >nul\r\n")
	if strings.TrimSpace(workingDir) != "" {
		cleaned := strings.ReplaceAll(strings.TrimSpace(workingDir), `"`, "")
		b.WriteString(fmt.Sprintf("cd /d \"%s\"\r\n", cleaned))
	}
	b.WriteString(normalizeCRLF(command))
	b.WriteString("\r\n")
	b.WriteString("set \"__RC_EXIT=%ERRORLEVEL%\"\r\n")
	b.WriteString("exit /b %__RC_EXIT%\r\n")
	return b.String()
}

func buildSHScript(command, workingDir, shellPathOverride string) string {
	usePOSIXSh := filepath.Base(strings.TrimSpace(shellPathOverride)) == "sh"
	var b strings.Builder
	if usePOSIXSh {
		b.WriteString("#!/bin/sh\n")
		b.WriteString("set -eu\n")
	} else {
		b.WriteString("#!/usr/bin/env bash\n")
		b.WriteString("set -euo pipefail\n")
	}
	if strings.TrimSpace(workingDir) != "" {
		escaped := strings.ReplaceAll(strings.TrimSpace(workingDir), "'", `'\''`)
		b.WriteString(fmt.Sprintf("cd '%s'\n", escaped))
	}
	b.WriteString(normalizeLF(command))
	b.WriteString("\n")
	return b.String()
}

func normalizeCRLF(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.TrimRight(s, "\n")
	return strings.ReplaceAll(s, "\n", "\r\n")
}

func normalizeLF(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimRight(s, "\n")
}
