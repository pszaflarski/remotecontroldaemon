# RemoteControlDaemon (`rcdaemon`)

Let AI assistants (like the consumer Gemini app, Claude etc.) or remote workflows run commands on your Windows or Linux computer via Google Drive—no open firewall ports, port forwarding, or inbound SSH required.

`rcdaemon` watches a Google Drive (or local synced) `inbox/` folder for YAML job files, runs them using your machine's native shell (`ps1`, `bat`, or `sh`), streams live logs to `processing/`, saves finished outputs to `completed/`, and uploads supplementary deliverables (diffs, reports, screenshots) to `artifacts/`.

---

## Quick Start (4 Steps)

### Step 1: Build & Create `.env`

Requires Go (`go` 1.22+). From the repository folder:

```powershell
# Windows
go build -o rcdaemon.exe ./cmd/rcdaemon
Copy-Item .env.example .env
```

```bash
# Linux
go build -o rcdaemon ./cmd/rcdaemon
cp .env.example .env
```

Open `.env` and optionally set `COMPUTER_NAME` (leave blank/`auto` to use your machine's lowercased hostname).

---

### Step 2: Choose How to Sync With Google Drive

Pick **one** of the three sync methods below:

| Method | Best For | Works Before Login (Service)? | OS Support | GCP OAuth Setup? | Notes |
| --- | --- | --- | --- | --- | --- |
| **A. Direct Google Drive API** *(Recommended)* | Reliable unattended 24/7 operation with Gemini | Yes (`LocalSystem` / `root`) | Windows & Linux | One-time (free) | Supports raw `.yaml` + Google Docs, auto-publishes Drive folder IDs in `host_info.yaml`, supports `scratchpad-get` |
| **B. Google Drive for Desktop** *(Easiest)* | Quickest local setup with zero API/OAuth config | No (requires signed-in user) | Windows & macOS | None | Simplest setup, but has important service/feature limitations (see below) |
| **C. `rclone`** *(Alternative)* | Non-Drive remotes (Dropbox, OneDrive, S3, SFTP) | Yes (`LocalSystem` / `root`) | Windows & Linux | Required for Drive | External binary; Google Drive remotes in `rclone` also require your own GCP OAuth credentials |

#### Option A: Direct Google Drive API (Recommended)

Runs directly inside `rcdaemon` using an OAuth 2.0 refresh token—works headlessly before user login on Windows and Linux with no external binary.

1. **Create Google Cloud OAuth Desktop credentials:**
   - Open Google Cloud Console → select or create a project → enable the **Google Drive API**.
   - Configure the **OAuth consent screen** (External or Internal).
     - **Important:** If using an **External** personal Gmail consent screen, click **Publish App** (you can leave it unverified for personal use) so refresh tokens do not expire after 7 days (Testing mode tokens expire in 7 days).
   - Go to **Credentials → Create Credentials → OAuth client ID → Desktop app**, download the JSON, and save it as `gdrive_credentials.json` next to `.env` (or set `GDRIVE_CREDENTIALS_FILE` in `.env`).
2. **Run one-time authorization:**
   ```powershell
   .\rcdaemon.exe --env .\.env gdrive-auth
   ```
   Sign in via your browser. This saves `gdrive_token.json`, creates `RemoteControlMessaging/<COMPUTER_NAME>/{inbox,processing,completed,archive,scratchpad,artifacts}` on Drive, publishes `host_info.yaml`, and prints `GDRIVE_FOLDER_ID=...`.
   *(You can re-verify folders anytime with `.\rcdaemon.exe --env .\.env init-remote`, and inspect/fetch `scratchpad/` files with `scratchpad-list` / `scratchpad-get <name> <dest>`.)*
3. **Enable Drive sync in `.env`:**
   ```dotenv
   GDRIVE_ENABLED=true
   # Optionally pin the printed folder ID:
   GDRIVE_FOLDER_ID=<printed-folder-id>
   ```

#### Option B: Google Drive for Desktop (No GCP Project)

If you already use **Google Drive for Desktop** and want to skip Google Cloud OAuth setup completely, you can let Google Drive for Desktop sync the messaging folders and point `rcdaemon` at the local path:

1. Leave `GDRIVE_ENABLED=false` and `RCLONE_ENABLED=false` in `.env`.
2. Point `MESSAGING_DIR` to a folder inside your synced Google Drive (for example, `G:\My Drive\RemoteControlMessaging\<COMPUTER_NAME>` or a mirrored local Drive folder):
   ```dotenv
   MESSAGING_DIR=G:\My Drive\RemoteControlMessaging\my-pc
   GDRIVE_ENABLED=false
   RCLONE_ENABLED=false
   ```
3. Run `rcdaemon` inside your logged-in user session (`.\rcdaemon.exe --env .\.env run` or a user logon task).

> [!IMPORTANT]
> **Limitations of Google Drive for Desktop mode:**
> - **Requires an active user login (not `LocalSystem`):** Google Drive for Desktop runs in your signed-in user session. On Windows, the `LocalSystem` service account cannot access user-mounted `G:\` virtual drives and will not sync before login. If you want background startup, run `rcdaemon` via a user logon task (or switch Google Drive for Desktop to **Mirror files** mode, noting it still only syncs while logged in).
> - **Windows & macOS only:** Google Drive for Desktop is not available on Linux.
> - **Raw `.yaml` files only (no Google Docs export):** Native Google Docs appear on disk as `.gdoc` shortcut stubs rather than readable text, so remote agents must upload raw `.yaml` files.
> - **No automatic Drive folder IDs in `host_info.yaml`:** Because `rcdaemon` is not calling the Drive API, it does not auto-publish Google Drive folder IDs (`inbox_id`, `completed_id`, etc.) to `host_info.yaml`—agents navigate by folder path (or a manually written `host_info.yaml`).
> - **Local `scratchpad/` access instead of `scratchpad-get`:** The `scratchpad-list` / `scratchpad-get` CLI helpers require `GDRIVE_ENABLED=true` or `RCLONE_ENABLED=true`; in desktop-sync mode, job scripts can read `scratchpad/` directly from the local synced folder path.

#### Option C: Alternative Sync via `rclone` (Dropbox, OneDrive, S3, SFTP, etc.)

Use `rclone` if you want headless sync with another cloud provider (or prefer an `rclone`-managed workflow).

> [!NOTE]
> `rclone` retired its built-in public `client_id` / `client_secret` for Google Drive, so configuring a Google Drive remote in `rclone` also requires creating your own Google Cloud OAuth Desktop credentials. For Google Drive, **Option A (`GDRIVE_ENABLED=true`)** is recommended because it requires no external binary, avoids per-poll subprocess overhead, and supports Google Docs in `inbox/`.

1. **Install `rclone`:**
   - Windows: `winget install Rclone.Rclone`
   - Linux: install via your package manager or `https://rclone.org/install/`.
2. **Run one-time `rclone` authorization:**
   ```powershell
   .\rcdaemon.exe --env .\.env rclone-setup
   ```
   Follow the prompts to create a remote named `gdrive` (for Google Drive, provide your GCP OAuth `client_id` and `client_secret`, or choose any other `rclone` remote type). `rcdaemon` creates the remote subfolders automatically and prints the exact `RCLONE_BIN` path.
3. **Enable `rclone` sync in `.env`:**
   ```dotenv
   RCLONE_ENABLED=true
   RCLONE_BIN=<printed-full-path-to-rclone.exe>
   RCLONE_CONFIG_FILE=rclone.conf
   RCLONE_REMOTE=gdrive:RemoteControlMessaging
   ```

---

### Step 3: Run & Install as a Background Service

#### 1. Test interactively first
```powershell
# Windows
.\rcdaemon.exe --env .\.env run
```
```bash
# Linux
./rcdaemon --env ./.env run
```
Confirm it starts cleanly (and creates/syncs `RemoteControlMessaging/<COMPUTER_NAME>/` if using Option A or C), then press `Ctrl+C`.

#### 2. Install as a background service *(recommended for Option A & Option C)*

**Windows Service** (runs as `LocalSystem`; open an **Administrator** PowerShell):
```powershell
.\rcdaemon.exe --env C:\path\to\RemoteControlDaemon\.env install
.\rcdaemon.exe start
.\rcdaemon.exe status
```
To restart, stop, or remove later:
```powershell
Restart-Service RemoteControlDaemon
.\rcdaemon.exe stop
.\rcdaemon.exe uninstall
```

**Linux `systemd` Service** (runs as `root` with `Restart=always`):
```bash
sudo ./rcdaemon --env /opt/rcdaemon/.env install
sudo ./rcdaemon start
sudo ./rcdaemon status
```

---

### Step 4: Connect Your AI Assistant (Gemini, Claude, etc. — Skills)

When using Option A (`GDRIVE_ENABLED=true`) or Option C (`RCLONE_ENABLED=true`), each daemon automatically publishes `RemoteControlMessaging/<COMPUTER_NAME>/host_info.yaml` on startup containing its OS, supported shells, and subfolder info.

Set up the **base skill** first in your AI assistant (such as the Gemini app at `gemini.google.com` or Claude), then add the lightweight persona overlays that delegate all Drive queue mechanics to it:

1. **Base skill (required):** **[skills/remote-control-operator.md](skills/remote-control-operator.md)** — Save as **`remote-control-operator`**. Handles dynamic `host_info.yaml` discovery, `STOP` safety checks, raw `.yaml` file upload, `inbox/` readiness, `scratchpad/`, `artifacts/`, and mandatory context-based persona routing (`tech-support` for general requests, `coding-agent` for coding requests).
2. **Lightweight persona overlays (recommended — delegate to `remote-control-operator`):**
   - **[skills/tech-support.md](skills/tech-support.md)** — Save as **`tech-support`**. Friendly, plain-language helper for non-technical users and general computer requests.
   - **[skills/coding-agent.md](skills/coding-agent.md)** — Save as **`coding-agent`**. Project-focused coding assistant making heavy use of `scratchpad/` (project notes, staged scripts/patches) and `artifacts/` (diffs, test/build reports, previews).
3. **Optional per-computer pinning:** Set `DEFAULT_PERSONA=tech-support` or `DEFAULT_PERSONA=coding-agent` in `.env` (default: `auto`) to publish `default_persona` in `host_info.yaml` so your assistant prioritizes that overlay whenever interacting with that specific computer.

**Quick test:** Ask your assistant *"Which computers are available, and how much free disk space do I have?"*

---

## Security Checklist

Because `rcdaemon` executes commands from `inbox/` (as `LocalSystem` / `root` when installed as a service):
1. **Restrict permissions** on your Google Drive folder, local `messaging/` directory (especially `inbox/`), `.env`, and OAuth credential/token files so only you can create or modify jobs.
2. **Use least privilege when admin access isn't needed:** Set `FORCE_RUN_AS_USER=true` (with `DEFAULT_RUN_AS_USER`) in `.env` so every job drops privileges to a regular user account (and blocks `SYSTEM`/`root`), set `SERVICE_USER=<user>` for an unprivileged Linux `systemd` service during `install`, or run `rcdaemon` interactively (`rcdaemon run`) / as a user-level logon task.
3. **Write atomically** when dropping local jobs into `inbox/`: write to `job.yaml.tmp` first, then rename to `job.yaml` so the daemon never reads a partial file.
4. **Audit `completed/` and `archive/`**: every job preserves the original YAML in `archive/`, plus the generated script, metadata YAML, and full stdout/stderr log ending with `{script} ended successfully` or `{script} failed` in `completed/`.
5. **Emergency `STOP` folder (kill switch)**: create a folder named `STOP` inside the computer's root folder (next to `host_info.yaml` on Google Drive/remote, or inside `MESSAGING_DIR` locally). As soon as `rcdaemon` detects `STOP`, it immediately kills all running job process trees and refuses to claim any new jobs until **you** delete the `STOP` folder. Gemini skills also treat `STOP` as a hard halt and will never delete it.

---

## Reference & Advanced Details

### Architecture Overview

```mermaid
flowchart LR
    Agent["Gemini App (Phone / Voice / Web)"]
    Drive["Google Drive (Job Queue & Artifacts)"]
    PC["Home PC (rcdaemon)"]

    Agent -- "1. Upload .yaml job" --> Drive
    Drive -- "2. Sync / poll inbox (outbound only)" --> PC
    PC -- "3. Upload logs & artifacts" --> Drive
    Drive -- "4. Read results & reply" --> Agent
```

### Folder Lifecycle & Directional Sync Rule

```text
messaging/
  inbox/       <- Drop non-blank {name}.yaml here (blank files are ignored)
  archive/     <- Original inbox YAML moved here as {UTC}_{name}.yaml on claim
  processing/  <- Active {UTC}_input.yaml, {UTC}_input.{ps1|bat|sh}, {UTC}_output_part{n}.log
  completed/   <- Final {UTC}_input.yaml, {UTC}_input.{ext}, and consolidated {UTC}_output.log
  artifacts/   <- Supplementary files written by jobs to $RC_ARTIFACTS_DIR ({UTC}_<filename>)
  STOP/        <- Optional user-only kill-switch folder (in <computer_name>/ on remote or messaging/ locally)
```
*(Remote sync also provisions a `scratchpad/` folder on Drive/remote that the daemon never modifies or deletes, for agent notes, drafts, and staged scripts fetched via `scratchpad-get`.)*

**Directional sync rule (for Direct Drive API & `rclone`):**
- Remote agents **only write** new jobs to `inbox/` (and working files to `scratchpad/`) and **only read** from `processing/`, `completed/`, `archive/`, and `artifacts/`.
- `rcdaemon` downloads each new inbox job, moves it remotely from `inbox/` → `archive/{UTC}_{name}.yaml`, mirrors `{UTC}_input.*` and closed `{UTC}_output_part{n}.log` slices to `processing/`, and on completion uploads `{UTC}_input.*` + consolidated `{UTC}_output.log` to `completed/` (and supplementary outputs to `artifacts/`) while cleaning `processing/`.

### Input YAML Schema

```yaml
command: "echo Hello World"
# Optional per-job overrides:
# shell: bat               # ps1 | bat | sh (defaults to SCRIPT_TYPE in .env)
# working_dir: C:\Temp     # working directory for the script
# timeout_seconds: 300     # overrides DEFAULT_JOB_TIMEOUT
# run_as_user: auto        # optional: active desktop user or explicit user (headless fallback if signed out / UID switch on Linux)
```

*(When running as a Windows `LocalSystem` service, `run_as_user: auto` uses the active console/desktop session if someone is signed in and falls back to `DEFAULT_RUN_AS_USER` via headless `S4U` when no interactive session is active.)*

### Environment Variables Injected Into Every Job
- `RC_JOB_ID`: Job UTC ID (`YYYYMMDDTHHMMSSZ`)
- `RC_ARTIFACTS_DIR`: Per-job staging directory; any files written here are collected into `artifacts/` (and uploaded to remote `artifacts/`) and listed under `artifacts:` in `{UTC}_input.yaml`
- `RC_COMPUTER_NAME`: Configured `COMPUTER_NAME`
- `RC_DAEMON_BIN` & `RC_ENV_FILE`: Full paths to the `rcdaemon` binary and `.env` (for helper commands such as `scratchpad-get` and `stage-update`)

### Generated Job Metadata (`{UTC}_input.yaml`)

```yaml
input file name: example.yaml
command script: 20261130T180501Z_input.ps1
job_id: 20261130T180501Z
shell: ps1
status: succeeded
pid: 12345
started_utc: "2026-11-30T18:05:01Z"
finished_utc: "2026-11-30T18:05:02Z"
duration: 1.02s
exit_code: 0
archived_input: 20261130T180501Z_example.yaml
consolidated_log: 20261130T180501Z_output.log
log_parts_count: 1
```

### Full `.env` Configuration Reference

Copy `.env.example` to `.env` (or pass `--env /path/to/.env`). Relative paths such as `MESSAGING_DIR=messaging` are resolved relative to the directory containing the loaded `.env` file, so running as a Windows Service from `System32` works reliably. Real OS environment variables override `.env` entries.

| Variable | Default | Description |
| --- | --- | --- |
| `COMPUTER_NAME` | *(hostname)* | Per-machine folder name under remote root (`RemoteControlMessaging/<COMPUTER_NAME>/...`; blank/`auto` uses lowercased OS hostname) |
| `MESSAGING_DIR` | `messaging` | Root directory containing `inbox`, `processing`, `completed`, `archive`, `artifacts` |
| `SCRIPT_TYPE` | `auto` | `auto` (`ps1` on Windows, `sh` on Linux/macOS), `ps1`, `bat`, or `sh` |
| `SHELL_PATH` | *(empty)* | Optional explicit shell executable (`pwsh`, `powershell.exe`, `cmd.exe`, `/bin/bash`, `/bin/sh`) |
| `DEFAULT_RUN_AS_USER` | *(empty)* | Default user account for `run_as_user: auto` when headless (`DOMAIN\username` on Windows, `username` on Linux) |
| `FORCE_RUN_AS_USER` | `false` | When `true`, runs all jobs as `DEFAULT_RUN_AS_USER` (or `auto`) instead of `LocalSystem`/`root` and blocks privileged accounts |
| `SERVICE_USER` | *(empty)* | Optional OS user account configured during `rcdaemon install` (recommended for unprivileged Linux `systemd` services) |
| `DEFAULT_PERSONA` | `auto` | Default Gemini persona overlay published to `host_info.yaml`: `auto` (context-based), `tech-support`, or `coding-agent` |
| `POLL_INTERVAL` | `1s` | How frequently `inbox/` is scanned |
| `LOG_ROTATION_INTERVAL` | `60s` | Time slice per `{UTC}_output_part{n}.log` file |
| `LOG_FLUSH_INTERVAL` | `5s` | How frequently buffered output is flushed to disk |
| `MAX_CONCURRENT_JOBS` | `10` | Max concurrent jobs (`0` = unlimited) |
| `DEFAULT_JOB_TIMEOUT` | `0` | Default per-job timeout (`0` = no timeout) |
| `SHUTDOWN_GRACE_PERIOD` | `30s` | Wait time for active jobs during daemon shutdown |
| `DAEMON_LOG_FILE` | *(empty)* | Optional file path for daemon operational logs (in addition to stderr) |
| `INBOX_SETTLE_DELAY` | `2s` | How long a local `inbox/` file's size & mtime must remain unchanged before claiming (`0` = immediate) |
| `FILE_OP_MAX_RETRIES` | `5` | Max retries for transient file move/remove locks (exponential backoff) |
| `FILE_OP_RETRY_BACKOFF` | `100ms` | Initial backoff duration for `FILE_OP_MAX_RETRIES` |
| `GDRIVE_ENABLED` | `false` | Enable built-in unattended Google Drive directional sync |
| `GDRIVE_CREDENTIALS_FILE` | `gdrive_credentials.json` | Path to Google Cloud OAuth 2.0 Desktop Client credentials JSON |
| `GDRIVE_TOKEN_FILE` | `gdrive_token.json` | Path where the OAuth refresh/access token is persisted |
| `GDRIVE_FOLDER_ID` | *(empty)* | Optional explicit Google Drive root folder ID (overrides `GDRIVE_FOLDER_NAME`) |
| `GDRIVE_FOLDER_NAME` | `RemoteControlMessaging` | Root Google Drive folder name created/reused when `GDRIVE_FOLDER_ID` is empty |
| `GDRIVE_POLL_INTERVAL` | `5s` | How often Google Drive `inbox/` is polled |
| `RCLONE_ENABLED` | `false` | Enable built-in unattended `rclone` directional sync (mutually exclusive with `GDRIVE_ENABLED`) |
| `RCLONE_BIN` | *(empty)* | Path to `rclone` executable (blank = search `PATH`; set full path for Windows `LocalSystem` service) |
| `RCLONE_CONFIG_FILE` | `rclone.conf` | Path to dedicated `rclone.conf` file (relative to `.env` directory if not absolute) |
| `RCLONE_REMOTE` | `gdrive:RemoteControlMessaging` | Remote root folder path in `rclone` (`remote:Folder`) |
| `RCLONE_POLL_INTERVAL` | `5s` | How often remote `inbox/` is polled via `rclone` |

### Self-Update (Remote Upgrades via a Job)

A job can't simply stop the service and replace `rcdaemon`: the daemon kills a job's whole process tree when it shuts down, and Windows locks a running `.exe`. Instead, the daemon updates itself:

1. A job builds (or downloads) the new binary to **a different path**, then runs `stage-update`, which runs the new binary's `version` command against the current `.env` to make sure it starts, and stages it as `rcdaemon(.exe).new`.
2. The daemon sees the staged file, **stops claiming new jobs** (queued jobs stay in `inbox/`), and **waits for every running job to finish** (including the staging job, so its log uploads normally). It never kills running jobs for an update.
3. Once idle, it drains remote uploads, swaps the binaries (previous binary kept as `rcdaemon(.exe).old`), and exits so the service manager restarts it on the new version (Windows service recovery / systemd `Restart=always`). In interactive `run` mode it relaunches itself.
4. The new `daemon_version` and `daemon_started_utc` appear in `host_info.yaml` once it's back.

**Windows (`ps1`) example job:**
```yaml
timeout_seconds: 600
command: |
  Set-Location C:\path\to\RemoteControlDaemon
  git pull --ff-only
  $new = Join-Path $env:TEMP "rcdaemon-new.exe"
  go build -o $new ./cmd/rcdaemon
  if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
  & $env:RC_DAEMON_BIN --env $env:RC_ENV_FILE stage-update $new
```

**Linux (`sh`) example job:**
```yaml
timeout_seconds: 600
command: |
  set -e
  cd /opt/rcdaemon/src
  git pull --ff-only
  go build -o /tmp/rcdaemon-new ./cmd/rcdaemon
  "$RC_DAEMON_BIN" --env "$RC_ENV_FILE" stage-update /tmp/rcdaemon-new
```

> [!NOTE]
> - The Windows service configures its own restart-on-failure recovery actions on startup, so services installed before this feature work without reinstalling.
> - To cancel a staged update before it applies, delete `rcdaemon(.exe).new`; the daemon resumes claiming jobs.
> - If the swap fails, the staged file is renamed to `rcdaemon(.exe).new.failed` and the daemon restarts on the old binary. To roll back manually, stop the service, rename `rcdaemon(.exe).old` back to `rcdaemon(.exe)`, and start it.
> - A long-running job delays the update until it finishes. Use the `STOP` folder if you need to force-halt everything first.

### Emergency Stop (`STOP` Folder)

You can immediately halt all activity on any machine from Google Drive (or locally) without SSH or remote desktop access:

- **Trigger:** Create an empty folder named `STOP` inside the computer's root folder—next to `host_info.yaml` (`RemoteControlMessaging/<COMPUTER_NAME>/STOP`) on Google Drive / `rclone`, or inside `MESSAGING_DIR` (`<MESSAGING_DIR>/STOP`) locally.
- **Immediate effect:** On the next poll tick, `rcdaemon` cancels all active jobs and kills every daemon-created process tree (standard jobs, interactive Windows WTS sessions, headless S4U tasks, and Unix UID-switched jobs), finalizes them in `completed/` as `failed` (`job halted: emergency STOP folder detected`), and refuses to claim any new local or remote jobs.
- **Fail-safe polling:** If checking for the remote `STOP` folder fails due to a transient network/API error, the poller skips claiming jobs on that tick rather than assuming it is safe to run.
- **How to resume:** Delete (or trash) the `STOP` folder yourself. `rcdaemon` continues checking for `STOP` on every poll interval even while halted and automatically resumes normal job processing on the next tick (no service restart required). Local and remote `STOP` folders are tracked independently.
- **Agent guardrails:** The Gemini skills check for `STOP` before submitting any job and are strictly forbidden from creating, renaming, moving, or deleting `STOP`—only the human user can clear it.

### User-Level Execution & Least Privilege (`FORCE_RUN_AS_USER` & `SERVICE_USER`)

By default, `rcdaemon` keeps `FORCE_RUN_AS_USER=false` and `SERVICE_USER=` (empty) so existing `LocalSystem` / `root` deployments continue working unchanged when updated. You can restrict permissions per machine in two ways:

1. **Enforce regular-user execution for every job (`FORCE_RUN_AS_USER=true`):**
   - Keeps the service able to start before login (and run `stage-update`), while ensuring **all job scripts** run under a non-admin user account:
     ```dotenv
     # Windows example
     DEFAULT_RUN_AS_USER=MYPC\peter
     FORCE_RUN_AS_USER=true
     ```
     ```dotenv
     # Linux example
     DEFAULT_RUN_AS_USER=peter
     FORCE_RUN_AS_USER=true
     ```
   - Jobs that omit `run_as_user` automatically run as `DEFAULT_RUN_AS_USER` (using an active desktop session on Windows if signed in, or headless S4U / Unix UID switch when signed out), or `auto` if `DEFAULT_RUN_AS_USER` is blank.
   - Any job targeting a privileged account (`SYSTEM`, `NT AUTHORITY\SYSTEM`, `LocalSystem`, `LocalService`, `NetworkService`, `root`, or machine `$` accounts)—or configuring `DEFAULT_RUN_AS_USER` to one—is rejected before execution.
   - `rcdaemon` publishes `force_run_as_user: true` in `host_info.yaml` and logs it on startup.

2. **Run the entire daemon as an unprivileged user (`SERVICE_USER` / user logon task):**
   - **Linux `systemd`:** Set `SERVICE_USER=<username>` in `.env` before running `sudo ./rcdaemon --env /opt/rcdaemon/.env install` to write `User=<username>` into the `systemd` unit file.
   - **Windows:** Run `rcdaemon.exe --env C:\path\to\.env run` via a standard user Task Scheduler task (without *Run with highest privileges*) instead of installing the `LocalSystem` service.

### Cross-Compiling for Linux (from Windows)

```powershell
$env:GOOS = "linux"
$env:GOARCH = "amd64"
go build -o rcdaemon-linux ./cmd/rcdaemon
```

## License

Licensed under the [MIT License](LICENSE).
