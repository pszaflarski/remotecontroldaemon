# RemoteControlDaemon (`rcdaemon`)

A lightweight, cross-platform Go daemon that watches a YAML `inbox/` directory, executes commands via generated OS-native wrapper scripts (`ps1`, `bat`, or `sh`) with concurrent job support, streams time-sliced logs (`_output_part{n}.log`), consolidates logs on completion, and installs cleanly as a privileged Windows Service (`LocalSystem`) or Linux `systemd` service (`root`).

## Folder Lifecycle

```text
messaging/
  inbox/       <- Drop non-blank {name}.yaml here (write to .tmp then rename atomically; blank files are ignored)
  archive/     <- Original inbox YAML moved here as {UTC}_{name}.yaml on claim
  processing/  <- Active {UTC}_input.yaml, {UTC}_input.{ps1|bat|sh}, {UTC}_output_part{n}.log
  completed/   <- Final {UTC}_input.yaml, {UTC}_input.{ext}, and consolidated {UTC}_output.log
  artifacts/   <- Supplementary files written by jobs to $RC_ARTIFACTS_DIR ({UTC}_<filename>)
```

### Environment Variables Injected Into Every Job
- `RC_JOB_ID`: Job UTC ID (`YYYYMMDDTHHMMSSZ`)
- `RC_ARTIFACTS_DIR`: Per-job staging directory; any files written here are collected into `artifacts/` (and uploaded to remote `artifacts/`) and listed under `artifacts:` in `{UTC}_input.yaml`
- `RC_COMPUTER_NAME`: Configured `COMPUTER_NAME`
- `RC_DAEMON_BIN` & `RC_ENV_FILE`: Full paths to the `rcdaemon` binary and `.env` (for helper commands such as `scratchpad-get`)

## Input YAML Schema

```yaml
command: "echo Hello World"
# Optional per-job overrides:
# shell: bat             # ps1 | bat | sh (defaults to SCRIPT_TYPE in .env)
# working_dir: C:\Temp   # working directory for the script
# timeout_seconds: 300   # overrides DEFAULT_JOB_TIMEOUT
```

### Generated Processing YAML (`{UTC}_input.yaml`)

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

## Configuration (`.env`)

Copy `.env.example` to `.env` (or pass `--env /path/to/.env`). Relative paths such as `MESSAGING_DIR=messaging` are resolved relative to the directory containing the loaded `.env` file, so running as a Windows Service from `System32` works reliably. Real OS environment variables override `.env` entries.

| Variable | Default | Description |
| --- | --- | --- |
| `COMPUTER_NAME` | *(hostname)* | Per-machine folder name under remote root (`RemoteControlMessaging/<COMPUTER_NAME>/{inbox,processing,completed,archive}`; blank/`auto` uses lowercased OS hostname) |
| `MESSAGING_DIR` | `messaging` | Root directory containing `inbox`, `processing`, `completed`, `archive` |
| `SCRIPT_TYPE` | `auto` | `auto` (`ps1` on Windows, `sh` on Linux/macOS), `ps1`, `bat`, or `sh` |
| `SHELL_PATH` | *(empty)* | Optional explicit shell executable (`pwsh`, `powershell.exe`, `cmd.exe`, `/bin/bash`, `/bin/sh`) |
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

## Building

### Windows
```powershell
go build -o rcdaemon.exe ./cmd/rcdaemon
```

### Cross-Compiling for Linux (from Windows)
```powershell
$env:GOOS = "linux"
$env:GOARCH = "amd64"
go build -o rcdaemon-linux ./cmd/rcdaemon
```

## Running & Service Installation

### Interactive Mode (for testing)
```powershell
.\rcdaemon.exe --env .\.env run
```

### Windows Service (runs as `LocalSystem` with Administrator/SYSTEM privileges)
Run in an **elevated (Administrator)** PowerShell terminal:
```powershell
.\rcdaemon.exe --env C:\path\to\RemoteControlDaemon\.env install
.\rcdaemon.exe start
.\rcdaemon.exe status
```
To stop or remove:
```powershell
.\rcdaemon.exe stop
.\rcdaemon.exe uninstall
```

### Linux `systemd` Service (runs as `root` with `Restart=always`)
```bash
sudo ./rcdaemon --env /opt/rcdaemon/.env install
sudo ./rcdaemon start
sudo ./rcdaemon status
```

## Unattended Google Drive Sync (Recommended: Direct Drive API)

Built-in Google Drive sync runs directly inside the `rcdaemon` service using an OAuth 2.0 refresh token, so it works headlessly before user login on Windows and on Linux without Google Drive for Desktop or an external `rclone` binary. It supports `.yaml`/`.yml` files as well as native Google Docs in `inbox/`, and publishes Drive folder IDs in `host_info.yaml`.

**Directional sync rule:**
- Remote agents **only write** `*.yaml` / `*.yml` files (or Google Docs) into Google Drive `inbox/` and **only read** from `processing/`, `completed/`, `archive/`, and `artifacts/`.
- `rcdaemon` downloads each new inbox job, moves it on Drive from `inbox/` → `archive/{UTC}_{name}.yaml`, mirrors `{UTC}_input.*` and closed `{UTC}_output_part{n}.log` slices to Drive `processing/`, and on completion uploads `{UTC}_input.*` + consolidated `{UTC}_output.log` to Drive `completed/` (and supplementary outputs to `artifacts/`) while cleaning Drive `processing/`.

### Step-by-step setup

1. **Create Google Cloud OAuth Desktop credentials:**
   - Open Google Cloud Console → select/create a project → enable the **Google Drive API**.
   - Configure **OAuth consent screen** (External or Internal).
     - **Important:** If using an **External** personal Gmail consent screen, click **Publish App** (keep it unverified/personal with just yourself as user, or switch to Production) so refresh tokens do not expire after 7 days (Testing mode tokens expire in 7 days).
   - Go to **Credentials → Create Credentials → OAuth client ID → Desktop app**, download the JSON, and save it as `gdrive_credentials.json` next to `.env` (or set `GDRIVE_CREDENTIALS_FILE` in `.env`).
2. **Run one-time authorization:**
   ```powershell
   .\rcdaemon.exe --env .\.env gdrive-auth
   ```
   Complete the browser sign-in. This saves `gdrive_token.json` and creates/verifies the `RemoteControlMessaging/<COMPUTER_NAME>/{inbox,processing,completed,archive,scratchpad,artifacts}` folders on Google Drive, printing `GDRIVE_FOLDER_ID=...` and the host folder URL. You can also create/verify folders anytime with `.\rcdaemon.exe --env .\.env init-remote`, and inspect/fetch `scratchpad/` files with `scratchpad-list` / `scratchpad-get <name> <dest>`.
3. **Enable Drive sync in `.env`:**
   ```dotenv
   GDRIVE_ENABLED=true
   # Optionally pin the printed folder ID:
   GDRIVE_FOLDER_ID=<printed-folder-id>
   ```
4. **Restart the service** (Administrator PowerShell on Windows):
   ```powershell
   Restart-Service RemoteControlDaemon
   ```

## Alternative: Unattended Remote Sync via `rclone`

Using `rclone` lets `rcdaemon` sync headlessly with any `rclone`-supported cloud storage backend (Dropbox, OneDrive, S3, SFTP, Google Drive, etc.) before user login on **Windows** and **Linux**, without Google Drive for Desktop.

> [!NOTE]
> `rclone` retired its built-in public `client_id` / `client_secret` for Google Drive, so configuring a Google Drive remote in `rclone` also requires creating your own Google Cloud OAuth Desktop credentials. For Google Drive, the built-in `GDRIVE_ENABLED=true` backend above is recommended because it requires no external binary, avoids per-poll subprocess overhead, and supports Google Docs in `inbox/`.

**Directional sync rule:**
- Remote agents **only write** `*.yaml` / `*.yml` files into remote `inbox/` and **only read** from `processing/`, `completed/`, `archive/`, and `artifacts/`.
- `rcdaemon` downloads each new inbox YAML, moves it remotely from `inbox/` → `archive/{UTC}_{name}.yaml`, mirrors `{UTC}_input.*` and closed `{UTC}_output_part{n}.log` slices to remote `processing/`, and on completion uploads `{UTC}_input.*` + consolidated `{UTC}_output.log` to remote `completed/` (and supplementary outputs to `artifacts/`) while cleaning remote `processing/`.

### Step-by-step setup

1. **Install `rclone`:**
   - Windows:
     ```powershell
     winget install Rclone.Rclone
     ```
   - Linux: install via your package manager or `https://rclone.org/install/`.
2. **Run one-time `rclone` authorization:**
   ```powershell
   .\rcdaemon.exe --env .\.env rclone-setup
   ```
   Follow `rclone`'s prompts to create a remote named `gdrive` (for Google Drive, provide your Google Cloud OAuth `client_id` and `client_secret`, or configure any other `rclone` remote type) and sign in. `rcdaemon` will automatically create/verify `RemoteControlMessaging/<COMPUTER_NAME>/{inbox,processing,completed,archive,scratchpad,artifacts}` on the remote and print the exact `RCLONE_BIN` path.
3. **Enable `rclone` sync in `.env`:**
   ```dotenv
   RCLONE_ENABLED=true
   RCLONE_BIN=<printed-full-path-to-rclone.exe>
   RCLONE_CONFIG_FILE=rclone.conf
   RCLONE_REMOTE=gdrive:RemoteControlMessaging
   ```
4. **Restart the service** (Administrator PowerShell on Windows):
   ```powershell
   Restart-Service RemoteControlDaemon
   ```

## Consumer Gemini App Skills (Dynamic Discovery)

Each daemon automatically publishes `<root>/<COMPUTER_NAME>/host_info.yaml` on startup and `init-remote` containing its OS, supported shells, and subfolder IDs. Set up the base skill first, then optionally add lightweight persona overlays that delegate all Drive queue mechanics to it:

1. **Base skill (required):** **[skills/remote-control-operator.md](skills/remote-control-operator.md)** — Save as **`remote-control-operator`**. Handles dynamic `host_info.yaml` discovery, raw `.yaml` file upload, `inbox/` readiness, `scratchpad/`, and `artifacts/`.
2. **Lightweight persona overlays (delegate to `remote-control-operator`):**
   - **[skills/tech-support.md](skills/tech-support.md)** — Save as **`tech-support`**. Friendly, plain-language helper for non-technical users.
   - **[skills/coding-agent.md](skills/coding-agent.md)** — Save as **`coding-agent`**. Project-focused coding assistant making heavy use of `scratchpad/` (project notes, staged scripts/patches) and `artifacts/` (diffs, test/build reports, previews).

## Security Checklist

Because `rcdaemon` executes commands from `inbox/` with `LocalSystem` / `root` privileges:
1. **Restrict directory ACLs/permissions** on `messaging/` (especially `inbox/`) and `.env` so only trusted administrators/processes can create or modify files.
2. **Write atomically** when dropping jobs into `inbox/`: write to `job.yaml.tmp` first, then rename to `job.yaml` so the daemon never reads a partial file.
3. **Audit `completed/` and `archive/`**: every job preserves the original YAML in `archive/`, the exact generated script, metadata YAML, and full stdout/stderr log ending with `{script} ended successfully` or `{script} failed` in `completed/`.
