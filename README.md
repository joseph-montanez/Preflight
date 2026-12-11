# preflight

Terminal-first deployment/synchronization tool for local projects and SFTP/FTP/FTPS targets.

## Current starter features

- YAML accounts/projects/tasks configuration
- Saved multi-step remote command tasks with live output (`Run` action or `-run`)
- SFTP key, ssh-agent, and password authentication
- FTP and explicit/implicit FTPS password authentication
- Scoped local/remote recursive scanning
- Multiple local-subfolder to remote-directory mappings per project
- `.gitignore` plus configured glob exclusions
- Size, modification-time, SHA-256, and normalized-text diff modes
- Live progress while scanning, comparing, and deploying files
- Side-by-side remote/local text diff preview with language-aware syntax highlighting
- Bubble Tea + Lip Gloss TUI
- Bubblezone row hit-testing
- Upload/download/delete/skip action selection
- Explicit deletion confirmation before execution
- Remote source browser: browse the server outside the sync flow and
  download any file or folder, including files the sync would ignore
  (mapped paths go to the project, unmapped paths pick a local folder)
- Local source browser: browse local files and upload anything, ignoring
  `.gitignore`; project `exclusions` stay visible (dimmed) and toggleable
- Interactive ssh shell: drop into the project's server with the account
  credentials (`t` in the folder browser or `-shell`)
- Concurrent transfer worker pool
- Temporary-file atomic replacement when remote rename is available
- Local timestamp preservation and SFTP remote timestamp preservation

## Requirements

- Go 1.23+

## Setup

```bash
mkdir -p ~/.config/preflight
cp config.example.yaml ~/.config/preflight/config.yaml
go mod tidy
go run ./cmd/preflight
```

Running without `-p` opens an action-first launcher. Pick what to do —
**Sync**, **Upload**, **Download**, **SSH**, **Manage**, or **Run** — then pick the
target: a project for Sync/Upload/Download, an account for SSH (including
accounts that are not linked to a project), a saved task for Run,
and no second step for Manage.
For Sync, a **local folder browser** opens at the selected project's `local_root`: descend into subfolders and
mark folders or individual files as sync scopes (or pick the root for a
full sync) — only then does preflight connect to the remote and scan. Upload
and Download skip the folder browser and go straight to their source
browsers. To
skip both steps:

```bash
go run ./cmd/preflight -p api-backend
```

Scoped synchronization:

```bash
go run ./cmd/preflight -p api-backend -path src/controllers
go run ./cmd/preflight -p api-backend -path public/index.php  # single file
```

### Per-folder remote mappings

A project can route unrelated local subfolders to different remote directories:

```yaml
projects:
  - id: "site"
    account_id: "prod-web"
    local_root: "/Users/dev/code/site"
    path_mappings:
      - local_path: "public"
        remote_path: "/var/www/site"
      - local_path: "deploy/config"
        remote_path: "/etc/site"
```

The folder browser works as before and still supports marking multiple folders.
Selecting the project root includes every mapping. Selecting `public/assets`
syncs it to `/var/www/site/assets`; selecting `deploy/config` syncs it to
`/etc/site`. Mappings must be non-overlapping and `local_path` is always
relative to `local_root`.

Existing projects that only have `remote_root` remain valid; it behaves like a
single mapping from the project root. In `preflight -manage`, select **Path
mappings** and press `Enter` to open the dedicated row editor. Local and remote
columns both support `Tab` completion; local results remain relative to the
project's Local root.

The compare phase opens `-compare` parallel connections (default 4) and
diffs files across them — each connection is used by exactly one worker,
so it works for SFTP and FTP alike. Tune with
`-compare 8` on fast links; credentials are only prompted once per run.

## Config manager

Manage accounts and projects interactively instead of hand-editing the YAML —
pick **Manage** in the startup launcher, or:

```bash
go run ./cmd/preflight -manage
```

The manager starts with an empty config when the file does not exist yet, so
it can also be used to create one from scratch. Accounts, projects, and tasks are
grouped in three tabbed lists. **Edits are written to disk immediately**: saving
a form (`Enter`) or confirming a delete persists `config.yaml` (and
`secrets.yaml`) right away, so quitting never loses work. `s` re-writes
manually, and if a write ever fails, `q` offers `y` save-and-quit / `n`
quit-without-saving / `esc` stay.

| Key | Action |
|---|---|
| `Tab`, `1`, `2`, `3` | Switch Accounts/Projects/Tasks section |
| `Enter` | Edit selected account/project/task |
| `T` | On the Accounts tab, open an SSH shell for the selected SFTP account; return to Manage when the shell exits |
| `N` | New account/project |
| `D` | Delete (confirmation; warns when an account is still referenced) |
| `S` | Write config to disk (forms already auto-save) |
| `Q` | Quit (`y` saves before quitting when there are unsaved changes) |

Inside an editor:

| Key | Action |
|---|---|
| `↑`/`↓`, `Tab`, `Shift+Tab` | Move between fields |
| `Tab` on a path field | Autocomplete: local dirs, `~/.ssh` key files, env var names, and remote directories listed live over the connection |
| `←`/`→`, `Space` | Cycle select fields and on/off toggles |
| `Enter` | Open the option list (selects with many options) or save the form |
| `Esc` | Cancel |
| `Ctrl+T` | Test the connection with the current values |

Inside the Path mappings editor:

| Key | Action |
|---|---|
| `↑`/`↓` | Select a mapping row |
| `Ctrl+←`/`Ctrl+→`, `Shift+Tab` | Select the local or remote column |
| `Tab` | Autocomplete local folders under Local root or remote folders over the live connection |
| `↑`/`↓`, `PageUp`/`PageDown`, `Home`/`End` | Browse a completion list while it is open |
| `Ctrl+N` / `Ctrl+D` | Add / remove a mapping |
| `Ctrl+↑` / `Ctrl+↓` | Reorder a mapping |
| `Enter` / `Esc` | Apply / cancel mapping changes |

Connection testing: `Ctrl+T` uses the typed secret first, then the stored
one, then `password_env`. Secrets are never written to `config.yaml` — the
"Password" / "Key passphrase" field stores them in `secrets.yaml` next to
the config file (created with `0600` permissions). Typing a new value
replaces the stored secret; `Ctrl+X` on that field clears it; leaving it
empty keeps the stored value. `password_env` remains an alternative source.

## Tasks

Tasks are named multi-step remote command runs, JetBrains-run-configuration
style. Pick **Run** in the startup launcher, or run one directly:

```bash
go run ./cmd/preflight -run deploy-apiv2
```

```yaml
tasks:
  - id: "deploy-apiv2"
    name: "Build apiv2 and restart"
    on_error: "stop"   # or "continue"
    steps:
      - account_id: "kiosks"
        workdir: "apiv2"
        run: "make build"
      - account_id: "kiosk-root"
        run: "supervisorctl restart apiv2"
```

Steps run in order. A step is either a **run** step (a command over SFTP —
FTP has no shell and is rejected for these) or an **upload** step (one
local file streamed to an absolute remote path, on SFTP or FTP/FTPS):

```yaml
  - id: "deploy-binary"
    name: "Stop, upload, restart"
    on_error: "stop"
    steps:
      - account_id: "kiosks"
        run: "systemctl --user stop apiv2"
      - account_id: "kiosks"
        upload: "dist/apiv2.bin"        # local path (~ and relative resolved where preflight runs)
        remote: "/opt/apiv2/apiv2.bin"  # absolute remote destination
      - account_id: "kiosks"
        run: "systemctl --user start apiv2"
```

`workdir` is entered with `cd` before `run`, so consecutive steps share
nothing except what the commands themselves persist on the server. One
connection opens per account and is reused across its steps; output streams
live under a `▸ [account] $ command` header per run step and a
`▸ [account] ↑ local → remote` header per upload step. A failing step stops
the run unless `on_error` is `"continue"`, and the exit status names the
failing step. Steps are non-interactive: no sudo prompts, no TTY, no stdin.
Uploads create the remote parent directory, write atomically via a
temporary file plus rename when the server supports it, and preserve the
local modification time when it can.
Remote `ssh exec` does not source login profiles, so profile `PATH` entries
(like a Go install) are missing by default — set `shell: "bash -lc"` on the
step to run it in a login shell:

```yaml
      - account_id: "kiosks"
        workdir: "apiv2"
        shell: "bash -lc"
        run: "make build"
```

Manage tasks on the manager's **Tasks** tab (`Enter` on the Steps row opens
the step editor: `Tab` on the KIND column toggles run/upload, `Tab` on the
account column completes it, `Ctrl+N`/`Ctrl+D` add/remove
rows, `Ctrl+↑`/`Ctrl+↓` reorder, `Enter` applies; upload rows use the
WORKDIR/LOCAL column for the local path and COMMAND/REMOTE for the remote
path, while the SHELL column holds an optional interpreter like `bash -lc`
for run steps).

### Running a step as another user (`become`)

When a server only allows `su` to root (rather than sudo), a run step can
become another user with the target user's password:

```yaml
accounts:
  - id: "prod-root"
    protocol: "sftp"
    host: "ssh.example.com"
    port: 22
    auth:
      type: "key"
      username: "deploy"          # log in as the ordinary user
      key_path: "~/.ssh/id_ed25519"
    become:                        # settings only; no step inherits this
      user: "root"
      mode: "su"                   # optional; empty defaults to "su"
      prompt_regex: "(?i)password:" # override for a localised su
      prompt_timeout: "10s"
      password_env: "PREFLIGHT_ROOT_PASSWORD"

tasks:
  - id: "install-apiv2"
    steps:
      - account_id: "prod-root"
        upload: "dist/apiv2.bin"
        remote: "/home/deploy/staging/apiv2.bin"
      - account_id: "prod-root"
        become: { user: "root" }   # this step only
        run: "install -o www-data -g www-data -m 755 /home/deploy/staging/apiv2.bin /var/www/api/apiv2.bin"
      - account_id: "prod-root"
        become: { user: "root" }
        run: "systemctl restart php-fpm"
```

The account block holds defaults; a step runs as another user **only** when
it sets its own `become` (`{user: root}`, or `{enabled: true}` to use the
account's default user), so a privileged step is always visible in the task
definition. The password is never in `config.yaml`: set it in
`secrets.yaml` as `accounts.<id>.become_password` (0600, separate from the
SSH `password` so an account can hold both), or point `password_env` at an
environment variable, or let preflight prompt for it at run time.

The step runs `su -l <user> -c '<command>'` on the connection already open
for the account, and its exit status is the command's own, so a failing
privileged step still fails the run. Two cases skip the password entirely:
the login user is already the target, or the login user is root
(`pam_rootok` authorises `su` from uid 0).

Limits worth knowing:

- **`become` only affects run steps.** The interactive **Shell** action still
  logs in as the account's login user, and sync, upload, download, and the
  remote browsers always act as that user too, because they use the SFTP
  subsystem, which the server runs as the login user. To write into a
  root-owned directory, upload as the login user (into a staging path it can
  write) and then `install`/`mv` it as root in a `become` step, as above —
  or give the directory a group the login user belongs to. For an interactive
  root shell, either `su -l` inside the shell (it prompts for the target's
  password) or use a real root account, below.
- **Check whether the server allows root login by key before reaching for
  `become`.** If `sshd -T | grep permitrootlogin` reports `yes` or
  `prohibit-password` (a.k.a. `without-password`), the simplest arrangement is
  a second account that logs in as `root` with its own key: the Shell action,
  sync, upload, and tasks then all run as root with nothing to type, and no
  password needs to be stored anywhere. `become` is for the case where root
  login really is closed (`PermitRootLogin no`) and `su` is the only way in.
  Keep the root key separate from the unprivileged one, so day-to-day logins
  do not carry root.
- `become` needs a PAM-based `su`; it is not sudo. If sudo is available, a
  per-command `NOPASSWD` sudoers rule is safer, because it needs no shared
  password and is logged server-side by whom it was invoked.
- A `become` step needs an SFTP account with key auth (or a password the
  transport already holds); command output arrives on one stream, because su
  needs a terminal and a terminal merges stdout and stderr.
- `become_password` belongs in `secrets.yaml`, never in `config.yaml`: a
  `password:` key under a `become:` block is not read by anything.

## Web interface

The same workflows are available in a browser UI (vanilla JS, no build
step, no CDN — everything ships embedded in the binary):

```bash
preflight -web
# or: preflight -web -addr 127.0.0.1:8443
```

The server prints the LAN URLs it listens on. Open one, then log in with
the startup token: either open the printed `/login?token=...` link once
(trust-on-first-use) or POST it to `/api/login` (`{"token": "..."}`), which
sets the session cookie and returns the CSRF token the SPA sends back on
every mutating request. Token precedence is `-web-token`, then
`PREFLIGHT_WEB_TOKEN`, then `secrets.yaml`, else a generated token that is
printed once and never stored.

TLS is on by default: with `tls_cert_file` + `tls_key_file` set the server
uses that pair, otherwise it generates a self-signed cert next to the
config on first start and prints its SHA-256 fingerprint — check it matches
before accepting the browser warning. `allow_plain_http: true` opts into
plain HTTP instead (LAN-only at most: the token and session then cross the
network unencrypted).

Scope parity with the TUI: dashboard, sync (scope browser, scan, plan
review, diff/pull, stale-checked execute, retry), download and upload scans
with their source/destination pickers, local/remote file editors (explicit
Save, 1 MiB text cap, conflict dialog), search, known-hosts handling, and
the full Manage CRUD plus task run/retry with live logs. The one deliberate
gap is the **interactive SSH shell** (`t` / `-shell`): it is terminal-only
and has no web equivalent. Secrets never leave the server: the browser only
ever sees metadata and modal round-trips, and the remote editor reuses the
stored-credential browse session (it fails closed with 503 when a secret
is missing — run a scan first).

Settings live under the `web:` block (all optional, validated on startup):

```yaml
web:
  addr: ":8443"
  tls_cert_file: ""
  tls_key_file: ""
  allow_plain_http: false
  browse_timeout_secs: 30
  workers: 4
  compare: 4
```

`-addr`, `-tls-cert`/`-tls-key`, and `-web-token` override the config in
memory for one run without writing anything back. The Manage page's **web
settings** tab edits the same fields (a restart applies them; listeners
never hot-reload).

Browser support: any modern browser with JavaScript, cookies, and
`EventSource` (job streaming); the UI follows the OS light/dark setting
with a manual toggle, and dashboard/jobs/run/manage/edit stay usable at
360 px wide for monitor/cancel/simple actions (wide plan tables scroll;
diff/review stays desktop-first).

Build:

```bash
go build -o preflight ./cmd/preflight
# or: make build  (also symlinks pfl -> preflight, so `pfl` works as an alias)
```

Windows:

```powershell
New-Item -ItemType Directory -Force "$HOME\.config\preflight"
Copy-Item .\config.example.yaml "$HOME\.config\preflight\config.yaml"
go mod tidy
.\build.ps1            # production build (trimpath + stripped symbols)
.\build.ps1 -Debug     # same as `make build` (go build -o preflight.exe .\cmd\preflight)
.\preflight.exe -p api-backend
```

`build.ps1` also writes a `pfl.cmd` shim next to `preflight.exe`, so with the
folder on your `PATH` you can run `pfl` in cmd/PowerShell as an alias for
`preflight` (arguments are forwarded as-is).

## TUI keys

Startup launcher (`preflight` without `-p`):

First pick the action — Sync, Upload, Download, SSH, Manage, or Run — then pick
the filtered target. SSH lists accounts only; Sync/Upload/Download list
projects only; Run lists saved tasks; Manage needs no target and opens the
config manager (same destination as `preflight -manage`).

| Key | Action |
|---|---|
| `↑`/`↓`, `j`/`k` | Move within the visible list |
| `Enter` | Confirm the action, then the project, account, or task |
| `1`–`6` | Jump to action N on the action menu |
| `1`–`9` | Jump to item N in the target list |
| `Esc` | Back to the action menu (from the target list) |
| `q`, `Esc` | Quit (from the action menu) |

A mode flag without `-p` (e.g. `preflight -remote`) skips the action menu
and goes straight to the target list for that action.

Folder browser (after selecting a project, unless `-path` is given):

| Key | Action |
|---|---|
| `↑`/`↓`, `j`/`k` | Move between entries |
| `Enter` on a folder | Descend into it |
| `Enter` on a file | Mark/unmark the file for deployment |
| `Space` | Mark/unmark the file or folder for deployment (multiple allowed; marking a folder includes its whole subtree) |
| `Enter` on `(select this folder)` | Deploy the marked files/folders (or the current folder if none marked) |
| `s` | Deploy the marked files/folders (or the current folder) |
| `←`, `Backspace`, `..` | Go up one level |
| `→` | Descend into the highlighted folder |
| `/` | Search folders and files anywhere under the project. The recursive index loads in the background, abbreviated segments work (`k/p/a` matches `kiosks/public_html/actions`), and ordered filters can narrow by path, type, extension, or contents. Arrows pick, `Enter` opens, `Alt+M` marks, `Alt+E` edits, and `Esc` returns to the list. `Tab` still autocompletes a plain path bash-style. |
| `e` | Open the configured terminal **editor** on the entry under the cursor (see below) |
| `q`, `Esc` | Quit |

The `/` search is an ordered pipeline separated by `|`. A plain first stage is
an implicit `%s` path search; use `%s` explicitly when placing a path search
later in the pipeline. Stages run left-to-right, so put a path or extension
filter before `%contents` to avoid opening unrelated files.

| Search | Meaning |
|---|---|
| `actions/ \| %ext *.php \| %contents: machines_demo` | PHP files below any matching `actions` path containing the literal text `machines_demo` |
| `actions \| %type: folder` | Matching folders only |
| `edit2 \| %type: file` | Matching files only |
| `%type: folder \| %s actions` | The same folder search with the path stage explicitly placed second |

`%type` accepts `file`, `folder`, `dir`, or `directory`. `%ext` accepts `php`,
`.php`, or glob forms such as `*.php`. Content matching is literal and
case-sensitive.

Remote source browser (pick **Download** in the launcher, or run `preflight -p <id> -remote`):

| Key | Action |
|---|---|
| `↑`/`↓`, `j`/`k` | Move between entries |
| `Enter` on a folder | Descend into it |
| `Enter` on a file | Mark/unmark the file for download |
| `Space` | Mark/unmark the file or folder (marking a folder downloads its whole subtree) |
| `s` / `Enter` on `(select marked)` | Start the download flow |
| `e` on a file | Download it to a temp file and open it in the configured editor — every save re-uploads it, and the temp file is cleaned up when you quit the editor (see below) |
| `←`, `Backspace`, `..` | Go up one level (`..` links the mapping roots and `/`, so anything on the server is reachable) |
| `→` | Descend into the highlighted folder |
| `/` | Filter the current folder's listing by name (files and folders; `Alt+M` marks the highlighted match, `Alt+E` edits it) |
| `q`, `Esc` | Back to the folder selection |

Remote downloads: nothing is filtered — files excluded by `.gitignore` or the project's `exclusions` are listed and downloadable. When a marked remote path sits under a `path_mapping`, it downloads to the project path (`local_root` + `local_path` + the suffix below the mapping root). Paths outside every mapping open a local folder picker (starting at `~`) and the absolute remote path is preserved under the chosen destination. A review list shows every file as `remote path → local destination`; `Enter` downloads with live progress, then `r` returns to the launcher and `b` re-opens the remote browser.

Local source browser (pick **Upload** in the launcher, or run `preflight -p <id> -upload`):

| Key | Action |
|---|---|
| `↑`/`↓`, `j`/`k` | Move between entries |
| `Enter` on a folder | Descend into it |
| `Enter` on a file | Mark/unmark the file for upload |
| `Space` | Mark/unmark the file or folder (marking a folder uploads its whole subtree) |
| `s` / `Enter` on `(select marked)` | Start the upload flow |
| `e` | Toggle project `exclusions`: OFF (default) uploads everything, ON skips dimmed `⊘` entries |
| `Alt+E` | Open the configured editor on the entry under the cursor (local file — no transfer needed) |
| `←`, `Backspace`, `..` | Go up one level (`..` links the mapping roots and the project root) |
| `→` | Descend into the highlighted folder |
| `/` | Filter the current folder's listing by name (files and folders; `Alt+M` marks the highlighted match, `Alt+E` edits it) |
| `q`, `Esc` | Back to the folder selection |

Local uploads: the browser starts at the project's mapped local paths (each labeled with its remote target) and lists **everything** — `.gitignore` never hides a file here, so gitignored files upload too. Files and folders matching the project's `exclusions` are shown dimmed with a `⊘` marker; the `e` key toggles whether they are skipped when building the upload list (OFF by default — everything uploads). If a marked path itself matches an exclusion, the whole folder is excluded outright regardless of the toggle. When a marked local path sits under a `path_mapping`, it uploads to the mapped remote path (`remote_path` + the suffix below the mapping's local folder). Paths outside every mapping open a remote folder picker (starting at `/`) and the project-relative path is preserved under the chosen destination. A review list shows every file as `local path → remote path`; `Enter` uploads with live progress, then `r` returns to the launcher and `b` re-opens the local browser.

Interactive shell (pick **SSH** in the launcher, press `T` on the Manage Accounts tab, or run `preflight -p <id> -shell`): preflight exits the TUI and hands the terminal to the system `ssh` client with the account's host, port, username and key — the shell itself is a normal ssh session (prompts, pty, and Ctrl+C all handled by ssh). The launcher SSH list includes unlinked accounts. When the stored secret (`secrets.yaml`) covers the account, it is fed to ssh via `SSH_ASKPASS`; otherwise ssh prompts interactively. FTP/FTPS accounts remain visible but show an SFTP-only hint instead of opening a shell, and `-shell` cannot be combined with `-remote` or `-upload`. Exit the shell to return to the screen that launched it.

Keep-alive: idle connections send keep-alive probes every `keepalive_interval` seconds (default 60, per account in `config.yaml` or the Manage account form, `0` disables). The interactive shell passes `ServerAliveInterval` (and `ServerAliveCountMax=3`) to the system `ssh` client — command-line flags, so they win over your `~/.ssh/config` while enabled. Sync, browse, upload, download, and task connections probe in-protocol instead: an SSH keep-alive request for SFTP, `NOOP` for FTP/FTPS. If the link truly dies, missed probes end the session after about three intervals instead of hanging. Keep-alive cannot override a server-side idle logout (e.g. a remote shell `TMOUT`, which counts keyboard input, not traffic).

Editor (`e` in the folder browser, or run `preflight -p <id>` with `editor: "hx"` set in config.yaml): the editor command is a plain command line (quotes honored, `~` expanded, no shell) — GUI editors that detach need a wait flag (e.g. `code --wait`). preflight exits the TUI, hands the terminal to the editor on the file or folder under the cursor, and returns to the folder browser with your marks intact when you quit the editor. In the remote source browser, `e` on a remote file downloads it to a temp copy, opens it in the editor, **re-uploads on every save** (debounced ~0.4 s, watched via the file system), and uploads the final state when you quit. If the editor exits with an error and the file changed, the temp copy is kept for recovery and the remote is left at the last uploaded version. Leave `editor` empty to disable the editor keys.

Sync review:

Text files or generated unified diffs larger than 1,000 lines are still marked
for upload/download, but the preview shows `(diff too large)` instead of
building and syntax-highlighting the full diff. Press `v` to explicitly load
and render the full diff anyway. Files over 1 MiB and log files
(`*.log` and rotated `*.log.*`) never enter the in-memory text diff engine;
they are compared accurately with streaming SHA-256 and show why the text diff
was skipped in the review. The `v` override is available for oversized text
files, but not for files skipped because they are logs.

| Key | Action |
|---|---|
| `j` / `k`, arrows | Select file |
| `Tab` | Focus the diff in a full-width view / return to the file list |
| `v` | Load and view an oversized text diff anyway |
| `Space` | Cycle action |
| `f` | Toggle filter: pending actions only / all files (default: pending only) |
| `u` | Upload |
| `d` | Download |
| `x` | Delete local/remote |
| `s` | Skip (the row stays visible so the choice can be reversed without rescanning) |
| `S` | Mark every changed file as skip (same reversible skip; identical files stay hidden, the diffs stay listed) |
| `i` | Ignore the file: adds it to the project's `exclusions` in config.yaml and removes it from the queue (no rescan needed) |
| `PageUp` / `PageDown` | Page through the list, or scroll the diff when focused |
| `Enter` | Execute selected plan |
| `r` | After a deploy: back to the launcher |
| `b` | After a deploy: back to the folder browser (same project, pick more folders) |
| `q` | Quit |

## Structure

```text
cmd/preflight/              CLI entry point
internal/config/           YAML schema/loading
internal/domain/           transport-independent types/interfaces
internal/diff/             hashing/text normalization/unified diff
internal/ignore/           .gitignore and glob matching
internal/local/            local filesystem scanner
internal/remote/           protocol client factory
internal/remote/sftpclient SFTP/SSH implementation
internal/remote/ftpclient  FTP/FTPS implementation
internal/remotebrowser/   remote source browser (download outside sync)
internal/syncer/           remote scan, planning, execution
internal/manage/           interactive config manager TUI (-manage / launcher Manage)
internal/picker/           action-first startup launcher TUI
internal/taskrun/          ordered remote-command task runner
internal/tui/              Bubble Tea review UI
internal/web/              browser UI tier (embedded SPA, job manager, file editors)
docs/ARCHITECTURE.md        planning/execution rules and next milestones
```

## Notes

The starter intentionally does not write passwords to `config.yaml`. Use
`password_env`, interactive prompting, or the `-manage` TUI, which stores
secrets in `secrets.yaml` (0600) next to the config file. SFTP host-key
verification is currently permissive so the starter is easy to bring up;
replace `ssh.InsecureIgnoreHostKey()` with a `known_hosts` callback before
production use.

The comment-stripping text normalizer is regex-based and language-agnostic. It is suitable as a deploy-diff heuristic, not as a source parser.
