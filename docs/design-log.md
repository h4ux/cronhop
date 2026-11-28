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

## Not doing (yet)

Web UI, settings window, editing remote crontabs, multi-user, secret storage, `@reboot`, status pages and badges, email alerts (use a webhook-to-email service).
