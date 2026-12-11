# Architecture

## Layers

```text
TUI
  -> sync planner / executor
      -> diff + ignore engines
      -> local scanner
      -> remote transport interface
          -> SFTP
          -> FTP / FTPS

Web (preflight -web; same planner/executor, no SSH shell)
  SPA (internal/web/static: hash routing, job SSE, plan review, editors)
  -> internal/web packages (server/auth/CSRF/TLS/headers/embed, scope/tree/search)
      -> job manager + SSE (sync/download/upload scan jobs, task runs)
      -> file editors (local atomic save, remote staging rename + conflict checks)
```

## Planning rules

- Browser-selected scopes are intersected with the project's non-overlapping
  `path_mappings`; every file receives fully resolved local and remote paths
  before comparison or execution.
- Local-only files default to Upload.
- Remote-only files default to Download.
- Existing files use the configured diff mode.
- Differing files use modification time as the default direction tie-breaker.
- Deletion is never selected automatically.
- Text mode uses normalized content to detect meaningful changes, then generates
  the unified diff from content that retains its original whitespace for display.
  Inputs are bounded to 1 MiB while reading; larger files and log files use the
  streaming binary hash path so metadata races cannot trigger an unbounded diff.
  The review UI can explicitly re-read an oversized text file and generate its
  full diff on demand.
- Binary mode prefers a remote `sha256sum` over SSH and falls back to streaming the file.

## Execution rules

1. Execute explicitly selected deletions first.
2. Ensure destination directories exist.
3. Execute upload/download transfers with the configured worker count.
4. Write transfers to `.preflight-tmp` staging files when rename is available.
5. Rename staging files over their destination.
6. Preserve modification time where supported.

FTP/FTPS operations are serialized on a single control connection. SFTP transfers can use the worker pool concurrently.

## Privilege escalation (`become`)

Run steps can execute as another user through `su`, for servers that allow
`su` to root but not sudo. The capability is a separate interface
(`domain.BecomeExecer`) rather than a flag on `domain.Execer`, so a transport
without a terminal (FTP) simply fails the type assertion that run steps
already do for `Execer`.

Two properties of `su` drive the implementation:

- `su` reads the password from `/dev/tty`, and `pam_unix` flushes the tty
  input queue immediately before that read. The password must be written
  **only after** the prompt appears, and a terminal must exist at all, so the
  transport allocates a pty and reads until the prompt matches.
- A pty merges stdout and stderr, so a become step has one output stream.

`su -l <user> -c <cmd>` runs on the connection already open for the account,
started with `session.Start` so the session carries `su`'s exit status (a
shell plus a trailing `exit` would report `exit`'s status and turn a failed
step into a green one). Two cases skip the password: the login user is
already the target, and the login user is root, because `pam_rootok`
authorises `su` from uid 0.

The privilege boundary is deliberate: **only run steps escalate**. Sync,
upload, download, and the remote browsers go through the SFTP subsystem,
which the server runs as the login user, so no transport change can make an
upload write as root. The Shell action is equally unaffected: it execs the
system ssh client with the account's login user, so an interactive session
is never silently privileged. The documented workflow is to stage as the
login user and install as root.

Where root login by key is enabled (`PermitRootLogin yes` or
`prohibit-password`), a second account that logs in as `root` is the better
answer than `become`: it needs no stored password, and it also covers sync
and upload. `become` exists for servers that have closed root login and
offer only `su`.

## TUI milestones

- Interactive account manager (done — `internal/manage`, launch with `-manage` or the launcher Manage action).
- Startup launcher (done — `internal/picker`; running without `-p` opens the action-first menu).
- Scope tree browser (done — `internal/browser`; pre-scan folder picker; the review `c` shortcut still just suggests a restart).
- Scan progress + scrolling/filtered review list (done — `internal/tui`: live stage/count progress, pending-only filter with `f`, paged scrolling, mouse wheel).
- Diff-mode/options modal for the `m` shortcut.
- Multi-select/check state for true batch toolbar operations.
- Per-transfer progress events and retry UI.
- Known-host management UI for SFTP.
