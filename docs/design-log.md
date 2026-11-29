# Design log

Short records of decisions and why. Add new entries at the bottom.

**D-001 Go, one static binary.** Fast to start, small, cross-compiles to macOS and Linux, no runtime to install.

**D-002 Use the system `ssh`, not a Go SSH library.** Users' `~/.ssh/config`, agent, keys, ProxyJump and known_hosts work unchanged. `BatchMode=yes` so a job never hangs on a password prompt.

**D-003 Config is one TOML file.** Easy to read, diff, version and share. No database.

**D-004 No IPC.** The daemon, CLI and (soon) the tray share the config and history files. Less code, nothing to keep in sync.

**D-005 Our own scheduling loop on wall-clock time.** `robfig/cron` only parses schedules. A loop that wakes at least every 30s sees laptop sleep, config edits and missed runs, with no extra watcher.

**D-006 Missed runs.** If a run is more than 1 minute late (asleep, off), `run-once` (default) runs it once and `skip` drops it. A backlog never causes a burst.

**D-007 No overlap.** If a job is still running when it's due again, the new run is skipped and logged.

**D-008 Import, don't manage, remote crontabs.** `cronhop import ssh://host` reads `crontab -l` and the jobs then run from cronhop. We never edit a server's crontab.

**D-009 Untrusted imports start paused.** Jobs imported from a URL or stdin are arbitrary commands, so they're written with `paused = true` for review.

**D-010 History is append-only JSONL plus one log file per run.** Plain files, greppable. The last 50 logs are kept per job.

**D-011 Three dependencies.** `robfig/cron/v3`, `BurntSushi/toml` and `fyne.io/systray`.

**D-012 Ideas from hosted cron services (cron-job.org).** Took: HTTP method, headers, body and basic auth; alerts on failure and recovery; auto-pause after N failures in a row; a preview of upcoming runs; per-job timezone. Left out: accounts, a hosted API, status pages, SSL-expiry checks. Those need a server, and cronhop has none.

**D-013 Alert on state changes, not on every failure.** One alert when a job starts failing, one when it recovers, one when it's auto-paused. A job failing every minute doesn't flood a channel.

**D-014 One webhook format for all chat tools.** The JSON includes both `text` (Slack, Telegram) and `content` (Discord), so no per-service code is needed.

**D-015 Pause state lives in `paused.json`, not the config.** `pause`, `resume`, auto-pause and (soon) the tray never rewrite the user's TOML, so comments and formatting stay. `paused = true` in the config still works for imports.

**D-016 Embed timezone data.** `time/tzdata` adds about 450 KB but makes `timezone` work on minimal Linux images that have no zoneinfo.

**D-017 Logo: the schedule grid.** A 3x3 grid of dots (a schedule) with one slot hopping out to the corner (a job sent to a remote host). Blue `#2563EB`, white dots, yellow `#FDE047` hop. The menu bar icon is the same mark in black on transparent, so macOS recolors it for light and dark menu bars. Files: `assets/logo.svg`, `assets/tray.svg`, `assets/wordmark.svg`.

**D-018 One scheduler per machine, enforced by a lock.** The daemon, the tray and a service all try `flock` on `scheduler.lock`. Whoever gets it schedules; the others become view and control panels. Jobs never run twice, and you can open the tray while a service runs.

**D-019 Web UI: one embedded page, token on every API call.** No framework or build step: one HTML file embedded in the binary. The token (random, stored 0600) goes in an `Authorization` header, which browsers can't send cross-site without CORS, so this also blocks CSRF and DNS-rebinding tricks. The page takes the token from the URL hash (never sent to the server or logs) and removes it from the address bar.

**D-020 Services: launchd on macOS, systemd on Linux.** macOS gets a login agent running the tray, since a menu bar needs a login session. Linux gets `cronhop daemon`: a system service as root, otherwise a user service with lingering. The unit sets `HOME` and `PATH`, because system services get neither and jobs need both.

**D-021 Releases: plain GitHub Actions, no goreleaser.** Linux builds are pure Go (cross-compiled). macOS builds need cgo for the menu bar, so they run on a Mac runner. `install.sh` downloads the right archive and checks it against `checksums.txt`.

**D-022 The tray icon is drawn in code.** The grid logo is a few circles, so `icon.go` renders the PNG (template icon on macOS, the blue tile on Linux) instead of shipping image files.

**D-023 Homebrew: a dedicated tap that updates itself.** `h4ux/homebrew-cronhop` gives a one-command install (`brew install h4ux/cronhop/cronhop`) without sharing a tap with unrelated projects. A scheduled workflow in the tap reads the latest cronhop release's `checksums.txt` and regenerates the formula, so the cronhop repo needs no cross-repo token. New releases reach brew within 6 hours, or right away by running the tap's `update` workflow. `brew services` runs the tray on macOS and the daemon on Linux.

**D-024 The GUI is the dashboard, opened from the menu bar.** One UI for macOS and Linux, with no native toolkit. The tray serves it on 127.0.0.1:8787, or a free port if that one is taken, and writes the address to `web.url` so `cronhop open` and the menu can find it. A native settings window would mean a GUI framework per OS for the same forms.

**D-025 Saving from the dashboard rewrites the config.** Creating, editing, deleting and importing jobs regenerates `jobs.toml` from the parsed jobs, so comments are lost. The previous file is kept as `jobs.toml.bak`, and the dashboard refuses to save over a config that doesn't parse, so a hand edit in progress is never clobbered. Pausing still goes to `paused.json` (D-015).

**D-026 Web imports only from URLs and SSH.** The dashboard can import from pasted text, an http(s) URL, or `ssh://host`, never a local file path, so the API can't be used to read files on the machine.

**D-027 Smart rules are our own schedule type, not cron.** Cron can't say "last day of the month", and "weekdays hourly, weekends every 3h" needs two crontab lines with two commands. A rule is days (named sets, weekdays, days of the month, last-of-month) plus times (every N within an optional window, or set times). The job's schedule is the earliest of its cron expression and its rules, so the scheduler, missed-run handling and previews didn't change. The first matching rule picks the command.

**D-028 Flows are one check step, not a workflow engine.** A check (HTTP or command), one condition, and variables read from the JSON result cover "run when X is ready" and "pass a value along" without a DAG, storage or a new language. An unmet condition records a skipped run (not a failure). A check that can't run fails the run, so a broken check gets noticed.

**D-029 Variables are escaped for where they go.** Values come from a remote response, so `{{name}}` is shell-quoted in commands, URL-escaped in URLs and stripped of line breaks in headers. Names with a leading dot (`{{.Field}}`, as in docker and Go templates) are left alone.

**D-030 Dropdowns with an escape hatch.** Every field with common values is a dropdown or a combo box (pick from a list or type your own): methods, schedules, days, intervals, conditions, header names and values, timeouts, failure counts, webhook URLs, JSON fields (filled from Test the check), and SSH hosts already in use.

**D-031 Update check: daily, notify once, show the right command, never self-update.** The scheduling process asks GitHub's public releases API once a day (hourly ticks make up for sleep) and remembers the last result in `update.json`, so the dashboard and tray read it without network calls. One desktop notification per new version. The update command depends on how cronhop was installed (Homebrew or the install script). It never replaces its own binary: package managers should own that. Opt-out: `check_updates = false`. Dev builds never check.

**D-032 Age conditions and importing cronhop files.** "Run if the last sync is more than 24h old" needs time math, so `older_than` / `newer_than` read timestamps (RFC 3339, dates, Unix seconds or milliseconds), and a missing time counts as never. Import accepts cronhop's own `[[job]]` files as well as crontab lines, so full jobs (headers, rules, checks) can be shared. Imports now save through the same path as the dashboard (atomic, `.bak` kept), which drops comments from `jobs.toml` (see D-025).

**D-033 Dashboard lists wrap instead of scrolling sideways.** Jobs and runs are rows that reflow (one column on a phone). A status is a colored label plus a stripe on the row's left edge, so it doesn't rely on color alone.

**D-034 A page per job, computed from runs.jsonl.** Uptime is the share of runs that succeeded over 24h, 7d and 30d; skipped runs don't count either way. The page shows the last 60 runs as a bar and the full history in pages of 50. A run's row expands to its output in place, and open rows stay open through the 5-second refresh.

**D-035 History limits: days and size.** Instead of 50 outputs per job (2 days for an hourly job), history is kept 30 days and up to 200 MB by default, both settable and 0 = no limit. The scheduling process applies them hourly: runs older than the limit go, with their outputs; over the size limit, the oldest outputs go first, then the oldest runs.

**D-036 Secrets are placeholders, filled in at run time.** `{{secret.NAME}}` keeps credentials out of the config, the dashboard and exports. macOS: the login Keychain through `/usr/bin/security` (the value goes in hex on stdin, so it never shows in a process list, and no cgo). Linux: a 0600 file in the state directory; the environment (`CRONHOP_SECRET_NAME`) wins, for containers. Secrets are filled in before check variables, so a remote value can't smuggle in `{{secret.X}}`. Output and errors are redacted. Credentials typed into sensitive headers move to the store on save and import, named after the site (`EXAMPLE_COM_TOKEN`), and the same value reuses its secret.

**D-037 Success checks reuse the check's conditions.** `[job.expect]` tests the job's own result (HTTP body or command stdout, up to 1 MB) with the same fields and operators as a check, so there's one condition language. Retries (`retries`, `retry_delay`, doubling, capped at an hour) wrap the run and its success check, not the check step.

**D-038 Chains are "after", not a workflow.** `after = ["a"]` runs a job each time `a` succeeds (not when skipped). A job may have only `after`. Unknown names and loops are config errors. Only the scheduling, tray and dashboard processes start chained runs; `cronhop run` runs just the one job.

**D-039 System cron is shown, not managed.** cronhop reads the user crontab, `/etc/crontab`, `/etc/cron.d` and the `cron.*` folders and shows them, read-only and marked as the system's. Moving a job from your own crontab comments its line out (`# moved to cronhop`), so it never runs twice; entries cronhop can't edit (root's files) are copied paused. systemd timers and launchd jobs aren't listed.

**D-040 Many machines over Tailscale (tsnet), not SSH.** Each cronhop joins the tailnet as its own device and serves the same API there; the local dashboard lists `cronhop-*` peers and proxies calls to them. Who may connect is Tailscale identity (WhoIs): the node's owner, plus logins and tags in `tailnet_allow`; tagged nodes have no owner, so they need the list. Requests over the tailnet must name the node as Host (no DNS rebinding) and carry a custom header (no cross-site forms). Proxying stops at one hop, and peers can't change another machine's tailnet settings. The cost: the binary grows from about 8 MB to about 21 MB.

**D-041 Public status only when asked.** `/status`, `/status.json` and `/badge/<job>.svg` need no token, so they're off by default and show only names, results and uptime.

**D-042 A Mac app without a paid developer account.** Releases include a universal `Cronhop.app` (lipo of the two cgo builds, `LSUIElement`, the Grid icon drawn by the binary itself), signed ad hoc. The `cronhop-app` cask clears the quarantine flag after install, which Gatekeeper would otherwise block. The release workflow signs and notarizes for real when the repository has a Developer ID certificate. Opened from Finder with no arguments, the app runs the tray, or opens the dashboard if cronhop is already running. "Open at login" writes the same launchd agent as `cronhop install`, and is hidden when `brew services` already starts cronhop.

**D-043 One controller; Tailscale when it's there, tailcat when it isn't (replaces D-040).** Giving each cronhop its own Tailscale device (tsnet) meant a second node on machines that already run Tailscale, and a Tailscale account on those that don't. Now one machine is the controller and the rest are members. A member on Tailscale serves the API on its Tailscale addresses (port 8786) and admits by identity as before; the controller finds members by asking each online device. A member without Tailscale serves over tailcat (Tailscale's data plane with no control server): its key, pre-shared key and relay region are kept, so its address survives restarts. The address is a secret, and the first controller to claim the machine with it is pinned: from then on tailcat only lets that key in (`AllowClient`), and every request is checked against it again. `cronhop fleet reset` makes a new address. Only the controller proxies, one hop, and fleet settings can't be changed through the fleet.

## Not doing (yet)

Settings window, multi-user, `@reboot`, systemd timers and launchd jobs in the system list, email alerts (use a webhook-to-email service).
