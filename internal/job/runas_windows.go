//go:build windows

package job

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wtsCurrentServerHandle = 0
	wtsUserNameInfoClass   = 5
	wtsDomainNameInfoClass = 7
)

var (
	modWtsapi32              = windows.NewLazySystemDLL("wtsapi32.dll")
	procWTSQuerySessionInfoW = modWtsapi32.NewProc("WTSQuerySessionInformationW")
)

type wtsSessionCandidate struct {
	SessionID uint32
	State     uint32
	Domain    string
	Username  string
	Qualified string
}

func executeRunAsUser(ctx context.Context, opts runAsOptions) runAsResult {
	target := strings.TrimSpace(opts.TargetUser)
	if target == "" {
		return runAsResult{UseCurrentProcess: true, Mode: "current"}
	}

	if cur, err := user.Current(); err == nil {
		if strings.EqualFold(target, "auto") && !isSystemUser(cur) {
			return runAsResult{
				ResolvedUser:      cur.Username,
				Mode:              "current",
				UseCurrentProcess: true,
			}
		}
		if !isSystemUser(cur) && normalizeUserMatch(target, cur.Username) {
			return runAsResult{
				ResolvedUser:      cur.Username,
				Mode:              "current",
				UseCurrentProcess: true,
			}
		}
	}

	sessions, _ := listWTSSessions()
	if sess, ok := pickWTSSession(sessions, target); ok {
		return runInteractiveSession(ctx, opts, sess)
	}

	return runS4UTask(ctx, opts, target)
}

func listWTSSessions() ([]wtsSessionCandidate, error) {
	var sessionsPtr *windows.WTS_SESSION_INFO
	var count uint32
	if err := windows.WTSEnumerateSessions(windows.Handle(wtsCurrentServerHandle), 0, 1, &sessionsPtr, &count); err != nil {
		return nil, fmt.Errorf("WTSEnumerateSessions: %w", err)
	}
	if sessionsPtr == nil || count == 0 {
		return nil, nil
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(sessionsPtr)))

	rawSessions := unsafe.Slice(sessionsPtr, count)
	out := make([]wtsSessionCandidate, 0, len(rawSessions))
	for _, s := range rawSessions {
		if s.State != windows.WTSActive && s.State != windows.WTSDisconnected {
			continue
		}
		username, err := queryWTSSessionString(s.SessionID, wtsUserNameInfoClass)
		if err != nil || strings.TrimSpace(username) == "" {
			continue
		}
		domain, _ := queryWTSSessionString(s.SessionID, wtsDomainNameInfoClass)
		qualified := username
		if domain != "" {
			qualified = domain + `\` + username
		}
		out = append(out, wtsSessionCandidate{
			SessionID: s.SessionID,
			State:     s.State,
			Domain:    domain,
			Username:  username,
			Qualified: qualified,
		})
	}
	return out, nil
}

func queryWTSSessionString(sessionID uint32, infoClass uint32) (string, error) {
	var buf uintptr
	var bytesReturned uint32
	r1, _, callErr := procWTSQuerySessionInfoW.Call(
		uintptr(wtsCurrentServerHandle),
		uintptr(sessionID),
		uintptr(infoClass),
		uintptr(unsafe.Pointer(&buf)),
		uintptr(unsafe.Pointer(&bytesReturned)),
	)
	if r1 == 0 {
		if callErr != nil && !errors.Is(callErr, syscall.Errno(0)) {
			return "", callErr
		}
		return "", errors.New("WTSQuerySessionInformationW failed")
	}
	if buf != 0 {
		defer windows.WTSFreeMemory(buf)
	}
	if buf == 0 || bytesReturned < 2 {
		return "", nil
	}
	return strings.TrimSpace(windows.UTF16PtrToString((*uint16)(unsafe.Pointer(buf)))), nil
}

func pickWTSSession(sessions []wtsSessionCandidate, targetUser string) (wtsSessionCandidate, bool) {
	if strings.EqualFold(strings.TrimSpace(targetUser), "auto") {
		consoleID := windows.WTSGetActiveConsoleSessionId()
		for _, s := range sessions {
			if s.SessionID == consoleID && s.State == windows.WTSActive && s.Username != "" {
				return s, true
			}
		}
		for _, s := range sessions {
			if s.State == windows.WTSActive && s.Username != "" {
				return s, true
			}
		}
		for _, s := range sessions {
			if s.State == windows.WTSDisconnected && s.Username != "" {
				return s, true
			}
		}
		return wtsSessionCandidate{}, false
	}

	for _, s := range sessions {
		if s.State == windows.WTSActive && normalizeUserMatch(targetUser, s.Qualified) {
			return s, true
		}
	}
	for _, s := range sessions {
		if s.State == windows.WTSDisconnected && normalizeUserMatch(targetUser, s.Qualified) {
			return s, true
		}
	}
	return wtsSessionCandidate{}, false
}

func prepareRunAsDir(jobID, targetAccount string) (string, string, error) {
	programData := strings.TrimSpace(os.Getenv("ProgramData"))
	if programData == "" {
		programData = `C:\ProgramData`
	}
	privDir := filepath.Join(programData, "RemoteControlDaemon", "runas", jobID)
	artifactsDir := filepath.Join(privDir, "artifacts")
	if err := os.MkdirAll(artifactsDir, 0o700); err != nil {
		return "", "", fmt.Errorf("create runas dir %q: %w", artifactsDir, err)
	}

	cmd := exec.Command(
		"icacls.exe", privDir,
		"/inheritance:r",
		"/grant:r", "SYSTEM:(OI)(CI)F",
		targetAccount+":(OI)(CI)F",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(privDir)
		return "", "", fmt.Errorf("set ACL on %q for %q: %w (%s)", privDir, targetAccount, err, strings.TrimSpace(string(out)))
	}
	return privDir, artifactsDir, nil
}

func runInteractiveSession(ctx context.Context, opts runAsOptions, sess wtsSessionCandidate) (res runAsResult) {
	var userToken windows.Token
	if err := windows.WTSQueryUserToken(sess.SessionID, &userToken); err != nil {
		return runAsResult{
			ResolvedUser: sess.Qualified,
			Mode:         "interactive",
			ExitCode:     -1,
			Err:          fmt.Errorf("WTSQueryUserToken(session %d, %q): %w", sess.SessionID, sess.Qualified, err),
		}
	}
	defer userToken.Close()

	privDir, artifactsDir, err := prepareRunAsDir(opts.JobID, sess.Qualified)
	if err != nil {
		return runAsResult{
			ResolvedUser: sess.Qualified,
			Mode:         "interactive",
			ExitCode:     -1,
			Err:          err,
		}
	}
	cleanup := func() { _ = os.RemoveAll(privDir) }
	defer func() {
		if res.Cleanup == nil {
			cleanup()
		}
	}()

	jobScriptPath := filepath.Join(privDir, "job."+opts.ScriptType)
	if err := copyFileWithPerm(opts.ScriptPath, jobScriptPath, 0o700); err != nil {
		return runAsResult{
			ResolvedUser: sess.Qualified,
			Mode:         "interactive",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("copy script for interactive session: %w", err),
		}
	}

	exe, args, err := ResolveShellCommand(jobScriptPath, opts.ScriptType, opts.ShellPath)
	if err != nil {
		return runAsResult{
			ResolvedUser: sess.Qualified,
			Mode:         "interactive",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          err,
		}
	}
	if resolved, lErr := exec.LookPath(exe); lErr == nil && resolved != "" {
		exe = resolved
	}
	cmdLine := buildWindowsCommandLine(exe, args)
	cmdLinePtr, err := windows.UTF16PtrFromString(cmdLine)
	if err != nil {
		return runAsResult{
			ResolvedUser: sess.Qualified,
			Mode:         "interactive",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("encode command line: %w", err),
		}
	}

	baseEnv, envErr := userToken.Environ(false)
	if envErr != nil {
		baseEnv = os.Environ()
	}
	mergedEnv := mergeEnv(baseEnv, buildJobEnvMap(opts.JobID, artifactsDir, opts.Cfg), defaultNonInteractiveEnv(), true)
	envBlockPtr, err := encodeUTF16EnvBlock(mergedEnv)
	if err != nil {
		return runAsResult{
			ResolvedUser: sess.Qualified,
			Mode:         "interactive",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("encode user environment: %w", err),
		}
	}

	sa := &windows.SecurityAttributes{
		Length:        uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		InheritHandle: 1,
	}
	var stdoutR, stdoutW, stderrR, stderrW windows.Handle
	if err := windows.CreatePipe(&stdoutR, &stdoutW, sa, 0); err != nil {
		return runAsResult{
			ResolvedUser: sess.Qualified,
			Mode:         "interactive",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("create stdout pipe: %w", err),
		}
	}
	if err := windows.SetHandleInformation(stdoutR, windows.HANDLE_FLAG_INHERIT, 0); err != nil {
		_ = windows.CloseHandle(stdoutR)
		_ = windows.CloseHandle(stdoutW)
		return runAsResult{
			ResolvedUser: sess.Qualified,
			Mode:         "interactive",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("configure stdout pipe: %w", err),
		}
	}
	if err := windows.CreatePipe(&stderrR, &stderrW, sa, 0); err != nil {
		_ = windows.CloseHandle(stdoutR)
		_ = windows.CloseHandle(stdoutW)
		return runAsResult{
			ResolvedUser: sess.Qualified,
			Mode:         "interactive",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("create stderr pipe: %w", err),
		}
	}
	if err := windows.SetHandleInformation(stderrR, windows.HANDLE_FLAG_INHERIT, 0); err != nil {
		_ = windows.CloseHandle(stdoutR)
		_ = windows.CloseHandle(stdoutW)
		_ = windows.CloseHandle(stderrR)
		_ = windows.CloseHandle(stderrW)
		return runAsResult{
			ResolvedUser: sess.Qualified,
			Mode:         "interactive",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("configure stderr pipe: %w", err),
		}
	}

	nulHandle, nulErr := windows.CreateFile(
		windows.StringToUTF16Ptr("NUL"),
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		sa,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	var stdIn windows.Handle
	if nulErr == nil {
		stdIn = nulHandle
	}

	si := windows.StartupInfo{
		Cb:        uint32(unsafe.Sizeof(windows.StartupInfo{})),
		Desktop:   windows.StringToUTF16Ptr(`winsta0\default`),
		Flags:     windows.STARTF_USESTDHANDLES,
		StdInput:  stdIn,
		StdOutput: stdoutW,
		StdErr:    stderrW,
	}
	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW)

	createErr := windows.CreateProcessAsUser(
		userToken,
		nil,
		cmdLinePtr,
		nil,
		nil,
		true,
		flags,
		envBlockPtr,
		nil,
		&si,
		&pi,
	)
	_ = windows.CloseHandle(stdoutW)
	_ = windows.CloseHandle(stderrW)
	if nulErr == nil {
		_ = windows.CloseHandle(nulHandle)
	}
	if createErr != nil {
		_ = windows.CloseHandle(stdoutR)
		_ = windows.CloseHandle(stderrR)
		return runAsResult{
			ResolvedUser: sess.Qualified,
			Mode:         "interactive",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("CreateProcessAsUser(%q): %w", sess.Qualified, createErr),
		}
	}

	defer windows.CloseHandle(pi.Thread)
	defer windows.CloseHandle(pi.Process)
	if opts.OnPID != nil {
		opts.OnPID(int(pi.ProcessId))
	}

	stdoutFile := os.NewFile(uintptr(stdoutR), "stdout")
	stderrFile := os.NewFile(uintptr(stderrR), "stderr")
	defer stdoutFile.Close()
	defer stderrFile.Close()

	var readerWG sync.WaitGroup
	readerWG.Add(2)
	go streamPipe(&readerWG, stdoutFile, "OUT", opts.LogWriter)
	go streamPipe(&readerWG, stderrFile, "ERR", opts.LogWriter)

	waitDone := make(chan struct{})
	var watchErrMu sync.Mutex
	var watchErr error
	go func() {
		select {
		case <-ctx.Done():
			cause := context.Cause(ctx)
			watchErrMu.Lock()
			if errors.Is(cause, ErrEmergencyStop) {
				watchErr = fmt.Errorf("job halted: %w", ErrEmergencyStop)
			} else {
				watchErr = fmt.Errorf("job canceled or timed out: %w", ctx.Err())
			}
			watchErrMu.Unlock()
			if errors.Is(cause, ErrEmergencyStop) {
				opts.LogWriter.WriteLine("INFO", "Terminating interactive user process tree due to emergency STOP...")
			} else {
				opts.LogWriter.WriteLine("INFO", "Terminating interactive user process tree due to timeout or shutdown...")
			}
			if kErr := killPIDTree(int(pi.ProcessId)); kErr != nil {
				opts.LogWriter.WriteLine("ERR", fmt.Sprintf("kill process tree error: %v", kErr))
			}
		case <-waitDone:
		}
	}()

	_, waitErr := windows.WaitForSingleObject(pi.Process, windows.INFINITE)
	close(waitDone)
	readerWG.Wait()

	var exitCodeU32 uint32
	if gcErr := windows.GetExitCodeProcess(pi.Process, &exitCodeU32); gcErr != nil {
		exitCodeU32 = 1
	}
	exitCode := int(int32(exitCodeU32))

	watchErrMu.Lock()
	termErr := watchErr
	watchErrMu.Unlock()

	var runErr error
	if waitErr != nil {
		runErr = waitErr
	}
	if termErr != nil {
		runErr = termErr
		if exitCode == 0 {
			exitCode = -1
		}
	} else if exitCode != 0 && runErr == nil {
		runErr = fmt.Errorf("exit status %d", exitCode)
	}

	return runAsResult{
		ResolvedUser: sess.Qualified,
		Mode:         "interactive",
		ExitCode:     exitCode,
		ArtifactsDir: artifactsDir,
		Cleanup:      cleanup,
		Err:          runErr,
	}
}

func runS4UTask(ctx context.Context, opts runAsOptions, requestedUser string) (res runAsResult) {
	resolvedUser := strings.TrimSpace(requestedUser)
	if strings.EqualFold(resolvedUser, "auto") {
		resolvedUser = strings.TrimSpace(opts.DefaultUser)
		if resolvedUser == "" {
			return runAsResult{
				Mode:     "s4u",
				ExitCode: -1,
				Err:      errors.New("no interactive Windows user session found for run_as_user: auto and DEFAULT_RUN_AS_USER is not configured"),
			}
		}
	}
	resolvedUser = qualifyWindowsAccount(resolvedUser)

	privDir, artifactsDir, err := prepareRunAsDir(opts.JobID, resolvedUser)
	if err != nil {
		return runAsResult{
			ResolvedUser: resolvedUser,
			Mode:         "s4u",
			ExitCode:     -1,
			Err:          err,
		}
	}
	cleanup := func() { _ = os.RemoveAll(privDir) }
	defer func() {
		if res.Cleanup == nil {
			cleanup()
		}
	}()

	jobScriptPath := filepath.Join(privDir, "job."+opts.ScriptType)
	if err := copyFileWithPerm(opts.ScriptPath, jobScriptPath, 0o700); err != nil {
		return runAsResult{
			ResolvedUser: resolvedUser,
			Mode:         "s4u",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("copy script for S4U task: %w", err),
		}
	}

	exe, args, err := ResolveShellCommand(jobScriptPath, opts.ScriptType, opts.ShellPath)
	if err != nil {
		return runAsResult{
			ResolvedUser: resolvedUser,
			Mode:         "s4u",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          err,
		}
	}
	if resolved, lErr := exec.LookPath(exe); lErr == nil && resolved != "" {
		exe = resolved
	}

	stdoutPath := filepath.Join(privDir, "stdout.log")
	stderrPath := filepath.Join(privDir, "stderr.log")
	pidPath := filepath.Join(privDir, "child.pid")
	exitCodePath := filepath.Join(privDir, "exit_code.txt")
	wrapperPath := filepath.Join(privDir, "s4u_wrapper.ps1")

	envOverrides := buildJobEnvMap(opts.JobID, artifactsDir, opts.Cfg)
	wrapperContent := buildS4UWrapperPS1(exe, args, stdoutPath, stderrPath, pidPath, exitCodePath, envOverrides, defaultNonInteractiveEnv())
	if err := os.WriteFile(wrapperPath, []byte(wrapperContent), 0o700); err != nil {
		return runAsResult{
			ResolvedUser: resolvedUser,
			Mode:         "s4u",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("write S4U wrapper script: %w", err),
		}
	}

	taskName := "RC_S4U_" + opts.JobID
	defer unregisterS4UTask(taskName)

	if err := registerAndStartS4UTask(taskName, resolvedUser, wrapperPath); err != nil {
		return runAsResult{
			ResolvedUser: resolvedUser,
			Mode:         "s4u",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          err,
		}
	}

	outTail := &fileTailState{}
	errTail := &fileTailState{}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	pidReported := false
	idlePollsAfterStart := 0
	var termErr error

	for {
		if !pidReported {
			if rawPID, pErr := os.ReadFile(pidPath); pErr == nil {
				if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(rawPID))); parseErr == nil && pid > 0 {
					pidReported = true
					if opts.OnPID != nil {
						opts.OnPID(pid)
					}
				}
			}
		}

		outTail.Drain(stdoutPath, "OUT", opts.LogWriter)
		errTail.Drain(stderrPath, "ERR", opts.LogWriter)

		if _, statErr := os.Stat(exitCodePath); statErr == nil {
			break
		}

		if idlePollsAfterStart >= 4 {
			state := queryS4UTaskState(taskName)
			if state != "" && state != "Running" && state != "Queued" {
				// Give file writes one brief flush cycle before leaving loop.
				time.Sleep(150 * time.Millisecond)
				outTail.Drain(stdoutPath, "OUT", opts.LogWriter)
				errTail.Drain(stderrPath, "ERR", opts.LogWriter)
				break
			}
		}

		select {
		case <-ctx.Done():
			cause := context.Cause(ctx)
			if errors.Is(cause, ErrEmergencyStop) {
				termErr = fmt.Errorf("job halted: %w", ErrEmergencyStop)
				opts.LogWriter.WriteLine("INFO", "Terminating headless S4U user task due to emergency STOP...")
			} else {
				termErr = fmt.Errorf("job canceled or timed out: %w", ctx.Err())
				opts.LogWriter.WriteLine("INFO", "Terminating headless S4U user task due to timeout or shutdown...")
			}
			if rawPID, pErr := os.ReadFile(pidPath); pErr == nil {
				if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(rawPID))); parseErr == nil && pid > 0 {
					_ = killPIDTree(pid)
				}
			}
			stopS4UTask(taskName)
			outTail.Drain(stdoutPath, "OUT", opts.LogWriter)
			errTail.Drain(stderrPath, "ERR", opts.LogWriter)
			outTail.FlushPartial("OUT", opts.LogWriter)
			errTail.FlushPartial("ERR", opts.LogWriter)
			return runAsResult{
				ResolvedUser: resolvedUser,
				Mode:         "s4u",
				ExitCode:     -1,
				ArtifactsDir: artifactsDir,
				Cleanup:      cleanup,
				Err:          termErr,
			}
		case <-ticker.C:
			idlePollsAfterStart++
		}
	}

	outTail.Drain(stdoutPath, "OUT", opts.LogWriter)
	errTail.Drain(stderrPath, "ERR", opts.LogWriter)
	outTail.FlushPartial("OUT", opts.LogWriter)
	errTail.FlushPartial("ERR", opts.LogWriter)

	rawExit, readErr := os.ReadFile(exitCodePath)
	if readErr != nil {
		return runAsResult{
			ResolvedUser: resolvedUser,
			Mode:         "s4u",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("headless S4U task ended without writing exit_code.txt: %w", readErr),
		}
	}
	exitCode, convErr := strconv.Atoi(strings.TrimSpace(string(rawExit)))
	if convErr != nil {
		return runAsResult{
			ResolvedUser: resolvedUser,
			Mode:         "s4u",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("invalid S4U exit code %q: %w", strings.TrimSpace(string(rawExit)), convErr),
		}
	}

	var runErr error
	if exitCode != 0 {
		runErr = fmt.Errorf("exit status %d", exitCode)
	}
	return runAsResult{
		ResolvedUser: resolvedUser,
		Mode:         "s4u",
		ExitCode:     exitCode,
		ArtifactsDir: artifactsDir,
		Cleanup:      cleanup,
		Err:          runErr,
	}
}

func qualifyWindowsAccount(account string) string {
	a := strings.TrimSpace(account)
	if strings.HasPrefix(a, `.\`) {
		a = a[2:]
	}
	if !strings.ContainsAny(a, `\/`) && !strings.Contains(a, "@") {
		if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
			return strings.TrimSpace(host) + `\` + a
		}
	}
	return a
}

func buildS4UWrapperPS1(exe string, args []string, stdoutPath, stderrPath, pidPath, exitCodePath string, overrides, defaults map[string]string) string {
	var b strings.Builder
	b.WriteString("\uFEFF")
	b.WriteString("$ErrorActionPreference = 'Stop'\r\n")
	for k, v := range overrides {
		b.WriteString(fmt.Sprintf("[Environment]::SetEnvironmentVariable('%s', '%s', 'Process')\r\n", psSingleQuote(k), psSingleQuote(v)))
	}
	for k, v := range defaults {
		b.WriteString(fmt.Sprintf("if ([string]::IsNullOrEmpty([Environment]::GetEnvironmentVariable('%s', 'Process'))) { [Environment]::SetEnvironmentVariable('%s', '%s', 'Process') }\r\n",
			psSingleQuote(k), psSingleQuote(k), psSingleQuote(v)))
	}

	quotedArgs := make([]string, 0, len(args))
	for _, a := range args {
		quotedArgs = append(quotedArgs, fmt.Sprintf("'%s'", psSingleQuote(a)))
	}
	argArrayLiteral := "@(" + strings.Join(quotedArgs, ", ") + ")"

	b.WriteString(fmt.Sprintf("$exePath = '%s'\r\n", psSingleQuote(exe)))
	b.WriteString(fmt.Sprintf("$argList = %s\r\n", argArrayLiteral))
	b.WriteString(fmt.Sprintf("$stdoutPath = '%s'\r\n", psSingleQuote(stdoutPath)))
	b.WriteString(fmt.Sprintf("$stderrPath = '%s'\r\n", psSingleQuote(stderrPath)))
	b.WriteString(fmt.Sprintf("$pidPath = '%s'\r\n", psSingleQuote(pidPath)))
	b.WriteString(fmt.Sprintf("$exitPath = '%s'\r\n", psSingleQuote(exitCodePath)))
	b.WriteString("$p = Start-Process -FilePath $exePath -ArgumentList $argList -NoNewWindow -PassThru -RedirectStandardOutput $stdoutPath -RedirectStandardError $stderrPath\r\n")
	b.WriteString("$null = $p.Handle\r\n")
	b.WriteString("Set-Content -LiteralPath $pidPath -Value $p.Id -Encoding ASCII\r\n")
	b.WriteString("$p.WaitForExit()\r\n")
	b.WriteString("$code = [int]$p.ExitCode\r\n")
	b.WriteString("$tmpExit = $exitPath + '.tmp'\r\n")
	b.WriteString("Set-Content -LiteralPath $tmpExit -Value $code -Encoding ASCII\r\n")
	b.WriteString("Move-Item -LiteralPath $tmpExit -Destination $exitPath -Force\r\n")
	b.WriteString("exit $code\r\n")
	return b.String()
}

func runPSStdin(ctx context.Context, script string) (string, error) {
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "-")
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func registerAndStartS4UTask(taskName, targetUser, wrapperPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	ps := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$taskName = '%s'
$userId = '%s'
$wrapperPath = '%s'
$action = New-ScheduledTaskAction -Execute 'powershell.exe' -Argument ('-NoLogo -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "' + $wrapperPath + '"')
$principal = New-ScheduledTaskPrincipal -UserId $userId -LogonType S4U
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -MultipleInstances Parallel
Register-ScheduledTask -TaskName $taskName -Action $action -Principal $principal -Settings $settings -Force | Out-Null
Start-ScheduledTask -TaskName $taskName
`, psSingleQuote(taskName), psSingleQuote(targetUser), psSingleQuote(wrapperPath))

	if out, err := runPSStdin(ctx, ps); err != nil {
		return fmt.Errorf("register/start S4U task %q for %q: %w (%s)", taskName, targetUser, err, out)
	}
	return nil
}

func queryS4UTaskState(taskName string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ps := fmt.Sprintf(`$t = Get-ScheduledTask -TaskName '%s' -ErrorAction SilentlyContinue
if ($null -ne $t) { Write-Output $t.State.ToString() }
`, psSingleQuote(taskName))
	out, err := runPSStdin(ctx, ps)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func stopS4UTask(taskName string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ps := fmt.Sprintf("Stop-ScheduledTask -TaskName '%s' -ErrorAction SilentlyContinue | Out-Null\r\n", psSingleQuote(taskName))
	_, _ = runPSStdin(ctx, ps)
}

func unregisterS4UTask(taskName string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ps := fmt.Sprintf("Unregister-ScheduledTask -TaskName '%s' -Confirm:$false -ErrorAction SilentlyContinue | Out-Null\r\n", psSingleQuote(taskName))
	_, _ = runPSStdin(ctx, ps)
}

type fileTailState struct {
	offset int64
	rem    []byte
}

func (f *fileTailState) Drain(path, stream string, lw *PartLogWriter) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()

	if _, err := file.Seek(f.offset, io.SeekStart); err != nil {
		return
	}
	chunk, err := io.ReadAll(file)
	if len(chunk) == 0 {
		return
	}
	f.offset += int64(len(chunk))

	// Strip UTF-8 BOM at offset 0 if present.
	if f.offset == int64(len(chunk)) {
		chunk = bytes.TrimPrefix(chunk, []byte{0xEF, 0xBB, 0xBF})
	}

	buf := append(f.rem, chunk...)
	f.rem = nil
	for {
		idx := bytes.IndexByte(buf, '\n')
		if idx < 0 {
			f.rem = append([]byte(nil), buf...)
			break
		}
		line := strings.TrimRight(string(buf[:idx]), "\r")
		lw.WriteLine(stream, line)
		buf = buf[idx+1:]
	}
}

func (f *fileTailState) FlushPartial(stream string, lw *PartLogWriter) {
	if len(f.rem) == 0 {
		return
	}
	line := strings.TrimRight(string(f.rem), "\r\n")
	if line != "" {
		lw.WriteLine(stream, line)
	}
	f.rem = nil
}

func psSingleQuote(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func buildWindowsCommandLine(exe string, args []string) string {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, syscall.EscapeArg(exe))
	for _, a := range args {
		parts = append(parts, syscall.EscapeArg(a))
	}
	return strings.Join(parts, " ")
}

func encodeUTF16EnvBlock(env []string) (*uint16, error) {
	filtered := make([]string, 0, len(env))
	for _, e := range env {
		if e == "" || strings.IndexByte(e, 0) >= 0 {
			continue
		}
		filtered = append(filtered, e)
	}
	sort.Slice(filtered, func(i, j int) bool {
		ki := filtered[i]
		if idx := strings.IndexByte(ki, '='); idx > 0 {
			ki = ki[:idx]
		}
		kj := filtered[j]
		if idx := strings.IndexByte(kj, '='); idx > 0 {
			kj = kj[:idx]
		}
		li := strings.ToLower(ki)
		lj := strings.ToLower(kj)
		if li != lj {
			return li < lj
		}
		return filtered[i] < filtered[j]
	})
	if len(filtered) == 0 {
		block := []uint16{0, 0}
		return &block[0], nil
	}
	var block []uint16
	for _, e := range filtered {
		block = append(block, utf16.Encode([]rune(e))...)
		block = append(block, 0)
	}
	block = append(block, 0)
	return &block[0], nil
}

func killPIDTree(pid int) error {
	if pid <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tk := exec.CommandContext(ctx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
	if err := tk.Run(); err == nil {
		return nil
	}
	if proc, err := os.FindProcess(pid); err == nil && proc != nil {
		return proc.Kill()
	}
	return nil
}
