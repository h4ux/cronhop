<p align="center"><img src="assets/wordmark.svg" width="260" alt="cronhop"></p>

<p align="center"><strong>Cron for your machine and all your servers, in one dashboard.</strong><br>One small Go binary for macOS and Linux, with a menu bar app, a web UI and a CLI.</p>

<p align="center">
  <a href="https://github.com/h4ux/cronhop/actions/workflows/ci.yml"><img src="https://github.com/h4ux/cronhop/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/h4ux/cronhop/releases/latest"><img src="https://img.shields.io/github/v/release/h4ux/cronhop?sort=semver" alt="Latest release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/h4ux/cronhop" alt="MIT license"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/h4ux/cronhop" alt="Go version"></a>
  <img src="https://img.shields.io/badge/platform-macOS%20%7C%20Linux-lightgrey" alt="macOS and Linux">
  <a href="https://github.com/h4ux/homebrew-cronhop"><img src="https://img.shields.io/badge/homebrew-h4ux%2Fcronhop-orange" alt="Homebrew tap"></a>
  <a href="https://goreportcard.com/report/github.com/h4ux/cronhop"><img src="https://goreportcard.com/badge/github.com/h4ux/cronhop" alt="Go Report Card"></a>
</p>

<p align="center"><img src="docs/images/dashboard.png" width="900" alt="The cronhop dashboard: machines in a sidebar, jobs with their recent runs, and the run history"></p>

<p align="center">
  <a href="#install">Install</a> ·
  <a href="#use">Use</a> ·
  <a href="#config">Config</a> ·
  <a href="#all-your-machines-the-fleet">Fleet</a> ·
  <a href="#security">Security</a> ·
  <a href="#contributing">Contributing</a>
</p>

## Why cronhop

Cron is great until you need to know whether a job ran, why it failed, or what runs on which server. cronhop keeps cron's simplicity (a schedule and a command) and adds what's missing: history and logs, alerts, retries, secrets, and one dashboard for every machine, without a database, an agent to install on servers, or opening ports.

## Features

- Run jobs **locally**, over **SSH** (it uses your `~/.ssh/config`, agent and jump hosts; nothing to install on the server), or as **HTTP** calls.
- **Import** existing crontabs from a file, a URL, a pipe, or a server's `crontab -l`.
- Handles sleep: a run missed while your laptop slept is done once on wake, or skipped (`on_missed`).
- Alerts on failure and recovery: desktop notification plus Slack, Discord, Telegram or any webhook.
- History and logs as plain files you can grep, with uptime per job.
- **Secrets** in the macOS Keychain (or a private file), used as `{{secret.NAME}}`, never shown in the config or logs.
- **Success checks** on a job's result (e.g. JSON `ok` equals `true`), **retries** with backoff, and **chains** (run B after A succeeds).
- Shows the machine's **own cron jobs** (crontab, `/etc/cron.d`, `cron.daily`...), marked as managed by the system, and moves them over in one click.
- **All your machines in one dashboard**: one cronhop is the controller; the others are reached over [Tailscale](https://tailscale.com) when they run it, or over the built-in [tailcat](https://github.com/tailscale/tailcat) when they don't. No ports opened, no account needed.
- Three ways to use it: a **menu bar app** (macOS, Linux desktops), a **web UI**, and a **CLI**.
- Updates itself if you want it to, the way it was installed.

## Screenshots

| Every machine in one place | A job's uptime and history |
| --- | --- |
| <img src="docs/images/fleet.png" alt="The dashboard showing another machine in the fleet"> | <img src="docs/images/job.png" alt="A job page with uptime, run strip and history"> |
| **The job editor** | **On a phone** |
| <img src="docs/images/editor.png" alt="Editing an HTTP job that uses a secret in its header"> | <img src="docs/images/phone.png" width="260" alt="The dashboard on a phone"> |

## Install

### Homebrew (macOS and Linux)

```sh
brew install h4ux/cronhop/cronhop
brew services start cronhop     # keep it running: menu bar app on macOS, scheduler on Linux
```

### Mac app

`Cronhop.app` shows up in Applications, Spotlight and System Settings → Menu Bar, and has an "Open at login" switch in its menu. It includes the `cronhop` command.

```sh
brew trust h4ux/cronhop          # newer Homebrew asks you to trust a tap before installing casks from it
brew install --cask h4ux/cronhop/cronhop-app
```

Use either the app or the formula above, not both. Or download `Cronhop_darwin_universal.zip` from the [latest release](https://github.com/h4ux/cronhop/releases/latest). The app is signed ad hoc, not notarized, so a downloaded copy needs `xattr -dr com.apple.quarantine Cronhop.app` once (the cask does that for you).

### Install script

One command installs the binary and starts cronhop as a service (systemd on Linux, a login item with the menu bar on macOS):

```sh
curl -fsSL https://raw.githubusercontent.com/h4ux/cronhop/main/install.sh | sh
```

With the web UI (Linux servers):

```sh
curl -fsSL https://raw.githubusercontent.com/h4ux/cronhop/main/install.sh | sh -s -- --web 127.0.0.1:8787
```

- As root it installs to `/usr/local/bin` and a system service; as a normal user, to `~/.local/bin` and a user service (with lingering, so it keeps running after you log out).
- The script verifies the download's SHA-256 checksum. Read it first if you like: [install.sh](install.sh).
- Options: `--no-service` (binary only), `--version v0.1.0`, `--join` (join your Tailscale fleet's controller right away).
- Or build it yourself: `go install github.com/h4ux/cronhop@latest` (on macOS this needs Xcode command line tools for the menu bar).

Remove the service with `cronhop uninstall` (your config and history are kept).

## Dashboard and menu bar

On macOS, `brew services start cronhop` (or the install script) runs the menu bar app. Click the grid icon:

- **Open cronhop…** opens the dashboard in your browser: create, edit and delete jobs, with a live preview of the next run times; import a crontab by pasting it, from a URL, or from a server over SSH; run now, pause and resume; run history and each run's output; settings for alerts, with a test button.
- Each job shows its status (✓ ok, ✗ failed, ● running, ⏸ paused). In the dashboard, click a job for its uptime and full run history. In the menu bar, a job's submenu has Run now, Pause/Resume, Show last log and its 5 most recent runs.
- An `!` next to the icon means a job is failing.

Don't see the icon? Recent macOS versions can keep new menu bar items hidden. Open System Settings → Menu Bar and switch on **cronhop**.

From a terminal, `cronhop open` (or just `cronhop`) opens the dashboard. The first time cronhop starts, it opens the dashboard by itself.

The menu bar app serves the dashboard on `127.0.0.1:8787`, on this computer only. On Linux desktops the tray works on panels with tray support (KDE, XFCE, or GNOME with the AppIndicator extension).

### Dashboard on a server

```sh
cronhop install --web 127.0.0.1:8787    # or: cronhop daemon --web 127.0.0.1:8787
cronhop open                            # prints the address with its token
```

Every API call needs the token (`cronhop web-token`). Anyone with it can create jobs, which means running commands as that user, so keep it on localhost and reach it with an SSH tunnel (`ssh -L 8787:127.0.0.1:8787 server`), or put it behind an HTTPS reverse proxy.

## Use

```sh
cronhop open                 # the dashboard (plain `cronhop` does the same)
cronhop edit                 # or edit ~/.config/cronhop/jobs.toml in $EDITOR
cronhop list                 # jobs, last result, next run
cronhop run db-backup        # run now (a test run; works even when paused)
cronhop next db-backup       # preview the next 5 run times
cronhop pause db-backup      # stop scheduling it; `resume` to undo
cronhop history [job]        # recent runs
cronhop logs db-backup       # output of the latest run
cronhop daemon               # run the scheduler in the foreground
cronhop tray                 # menu bar app
cronhop install              # start at login/boot; `uninstall` to remove
```

### Import crontabs

```sh
cronhop import ./crontab.txt
crontab -l | cronhop import -                         # your local crontab
cronhop import ssh://deploy@prod-1                    # that server's crontab; jobs keep running there
curl -s https://example.com/jobs.cron | cronhop import --target ssh://deploy@prod-1 -
```

Import also takes **cronhop job files** (`[[job]]` blocks, the same format as `jobs.toml`), with headers, rules and checks kept, so you can share or reuse full jobs: `cronhop import team-jobs.toml`, or paste the file into the dashboard's Import. A name that already exists gets `-2`.

Jobs that come from a URL or a pipe are added paused, so you can review them before they run.

## Config

```toml
notify = "https://hooks.slack.com/services/..."  # optional: alerts for every job

[[job]]
name        = "db-backup"
schedule    = "0 3 * * *"            # cron syntax, or @every 15m, @hourly, @daily
timezone    = "Europe/Berlin"        # optional, default: system timezone
target      = "ssh://deploy@prod-1"  # "local" (default), ssh://user@host[:port], or an http(s) URL
command     = "/opt/backup.sh"
timeout     = "30m"
on_missed   = "run-once"             # or "skip"
pause_after = 25                     # auto-pause after 25 failures in a row (0 = never)

[[job]]
name     = "rebuild-site"
schedule = "@daily"
target   = "https://user:pass@api.example.com/rebuild"  # user:pass = basic auth, hidden in `list`
method   = "POST"                                       # default GET
headers  = { Content-Type = "application/json" }
body     = '{"full": true}'
notify   = "https://discord.com/api/webhooks/..."       # per-job override
```

### Smart schedules (rules)

Instead of (or as well as) a cron expression, a job can have rules. Each rule picks days and times, and rules add up. A rule can also run its own command instead of the job's.

```toml
[[job]]
name    = "sync"
command = "/opt/sync.sh"

[[job.rule]]                      # weekdays, every hour
days  = "weekdays"
every = "1h"

[[job.rule]]                      # weekends and the last day of the month, every 3 hours, 08:00 to 20:00
days    = "weekends,last-of-month"
every   = "3h"
from    = "08:00"
to      = "20:00"
command = "/opt/sync.sh --full"   # optional: its own command

[[job.rule]]
days = "mon,fri"                  # mon..sun, weekdays, weekends, every-day, first-of-month, last-of-month, 1-31
at   = ["09:00", "17:30"]         # set times instead of every
```

When two rules fire at the same minute, the job runs once, and the first matching rule picks the command. The dashboard builds rules with dropdowns and shows the next runs and which command each will use.

### Flows: run only if a check passes

A job can check something first (a URL, or a command here or on a server) and run only if a condition on the result holds. Values from a JSON result become variables you can use as `{{name}}` in the command, URL, body or headers.

```toml
[[job]]
name     = "deploy-when-ready"
schedule = "*/5 * * * *"
command  = "/opt/deploy.sh {{version}}"

[job.when]
target = "https://ci.example.com/api/build/latest"   # or "local" / "ssh://host" plus command = "..."
path   = "build.state"   # JSON field (items.0.id for lists); "" = whole output; "@status" = HTTP status or exit code
op     = "equals"        # equals, not_equals, contains, not_contains, matches, gt, gte, lt, lte, exists, not_exists,
                         # older_than, newer_than (dates: value = 30m, 24h, 2d), is_today, not_today
                         # (in the job's timezone), or "" = always
value  = "ready"

[job.when.vars]
version = "build.version"   # {{version}} in the job; {{value}} and {{status}} are always there
```

- `older_than` / `newer_than` read the field as a time (RFC 3339, a date, or Unix seconds or milliseconds). A missing or empty time counts as "never", so `older_than` runs, for example "full sync if the last sync finished more than 24h ago, or never ran".
- If the condition isn't met, the run is recorded as **skipped**: not a failure, no alert.
- If the check itself can't run (network error, timeout), the run fails and alerts.
- Variables are shell-quoted in commands and URL-escaped in URLs, so a hostile value can't inject commands.
- In the dashboard, **Test the check** runs only the check. It shows whether the job would run, every variable's value, the exact command it would run, and the JSON fields it found to pick from.

### Secrets

Keep tokens and passwords out of `jobs.toml`: write `{{secret.NAME}}` wherever a job needs one (command, URL, headers, body, check), and cronhop fills it in only when the job runs.

```sh
cronhop secret set API_TOKEN      # asks for the value (or reads stdin)
cronhop secret list
```

```toml
[job.headers]
Authorization = "Bearer {{secret.API_TOKEN}}"
```

- On macOS values are kept in your login Keychain; on Linux in `~/.local/state/cronhop/secrets.json` (readable only by you). `CRONHOP_SECRET_<NAME>` in the environment overrides both, for containers and CI.
- Secret values are hidden as `[secret]` in run output and errors.
- A token typed straight into a job's header (`Authorization`, `Cookie`, `X-API-Key`...) in the dashboard, or in an imported file, is moved into a secret automatically. `cronhop secret lift` does the same for jobs written by hand.
- Manage them in the dashboard's **Secrets** window (or **Secrets…** in the menu bar): add, show, edit and delete them, and see which jobs use each one. A value is shown only when you click Show, and never through the fleet: the controller can change a machine's secrets but not read them.

### Success checks, retries and chains

```toml
[[job]]
name     = "sync"
schedule = "@hourly"
target   = "https://api.example.com/sync"
retries     = 3      # try again after 30s, then 1m, then 2m
retry_delay = "30s"

  [job.expect]       # 200 isn't enough: the body must say ok
  path  = "ok"       # a JSON field, "" for the whole output, or "@status"
  op    = "equals"   # same conditions as a check
  value = "true"

[[job]]
name    = "reindex"
after   = ["sync"]   # runs each time sync succeeds; no schedule of its own needed
command = "/opt/reindex.sh"
```

A failed success check fails the run (and alerts, and counts against uptime) like any other failure.

### System cron jobs

The dashboard lists the jobs the machine's own cron runs (your crontab, `/etc/crontab`, `/etc/cron.d/*`, and on Linux `/etc/cron.hourly|daily|weekly|monthly`), marked **managed by the system**, with their next run. **Move to cronhop** takes a job from your crontab: it becomes a cronhop job and its crontab line is commented out. Other entries can be copied (paused, since the system still runs the original). From a terminal: `cronhop system`.

### All your machines: the fleet

Pick one cronhop, say the one on your Mac, as the **controller**. Every other machine **joins**, and the controller's dashboard lists them all in its sidebar: pick one to see and manage its jobs, history, secrets and settings. No ports are opened anywhere.

On the controller:

```sh
cronhop fleet controller
```

On each server:

```sh
cronhop fleet join
```

On Tailscale, `fleet join` finds the controller and asks whether to let it manage this machine (`--yes` allows it without asking). It finds it either way round: by asking the devices on your tailnet, or, when your Tailscale access rules don't let servers reach the controller, by noticing the controller knocking (it looks in on every device about once a minute). The controller does the reverse: **Settings → Fleet** and `cronhop fleet scan` list the Linux and Mac devices on your tailnet that aren't in the fleet yet, each with one command to copy and run there. On Linux that's the install script with `--join`, which installs cronhop and joins in one go:

```sh
curl -fsSL https://raw.githubusercontent.com/h4ux/cronhop/main/install.sh | sh -s -- --join
```

How a machine is reached depends on whether it runs [Tailscale](https://tailscale.com):

- **With Tailscale running**, cronhop uses it: no setup. The controller finds the cronhops on your tailnet by itself. Only your own devices get in (Tailscale identity), plus logins and tags you allow on the machine with `cronhop fleet allow friend@example.com` or `cronhop fleet allow tag:ops`. **Tagged devices** (added with a tagged auth key) have no owner, so a tagged controller must be allowed by its tag; the controller lists a machine that turns it away, with the command to run there. From any of your devices you can also open a machine's dashboard at `http://<machine>:8786/`.
- **Without Tailscale**, cronhop uses [tailcat](https://github.com/tailscale/tailcat), built in: the same encrypted WireGuard tunnels, with no account and nothing to install. `cronhop fleet join` prints a private address. Add it on the controller, once:

  ```sh
  cronhop fleet add <address> [name]
  ```

  Or paste it in Settings → Fleet → Add machine. The first controller to add the machine is the only one let in from then on. Keep the address private until it's added. To pair again (a new controller, or a leaked address), run `cronhop fleet reset` on the machine for a new one.
- A server on Tailscale whose controller isn't: start cronhop there with `CRONHOP_FLEET_VIA=tailcat` to use tailcat anyway.
- **Tagged devices.** A device added to Tailscale with a tag belongs to the tag, not to you, so "your own devices" can't match it. If the controller is tagged, allow its tag on each machine, and know that every device with that tag gets in too. Ways to keep that tight:
  - Give the controller a tag of its own, `tag:cronhop`, and allow only that: `cronhop fleet allow tag:cronhop` (cronhop suggests it whenever the controller has it). `cronhop fleet acl` prints the policy to add in the Tailscale admin console: the tag's owner, and port 8786 open between the controller and the members both ways.
  - Or remove the controller's tag, so it's yours again, and allow your login (still needed when the machine itself is tagged): `cronhop fleet allow you@example.com`.
  - Or pair over tailcat (`CRONHOP_FLEET_VIA=tailcat`), which lets in exactly one controller's key, whatever the tags.

  `cronhop fleet allow` with no argument lists who's allowed; to take one out, edit `tailnet_allow` at the top of the config.

On the controller, the menu bar's **Machines** menu lists them too, and opens the dashboard on the one you pick. **Settings → Fleet** walks through the Tailscale side too. On the controller, it checks that Tailscale is running and that the machine has `tag:cronhop`, and gives the access rule to copy, with links to the admin console. On a member, it lists the controllers it found, with an **Allow** button each, and who's allowed now, with **Remove**.

The fleet uses port 8786 on Tailscale. If that's taken, pick another with `cronhop fleet port <number>` or in Settings → Fleet, and use the same port on every machine (the rule from `cronhop fleet acl` follows it).

`cronhop fleet` shows where a machine stands; `cronhop fleet leave` takes it out. The fleet runs in the process that schedules jobs (the menu bar app or the service). tailcat connects through Tailscale's free relays (`tailcat.dev`) to set up the tunnel, then goes direct when the network allows; your jobs and data are encrypted end to end either way.

### Status page and badges

Turn on Settings → Status page (or `status_page = true`) for a read-only page at `/status` (plus `/status.json`) and a badge per job at `/badge/<job>.svg`. They show only job names and results, never commands, targets or output, and need no token, so anyone who can reach the address can see them.

### Export

`cronhop export jobs.toml` (or Settings → Export) writes your jobs as a file to back up or share. Credentials become `{{secret.NAME}}`, passwords in URLs become `REPLACE_ME`, and alert webhooks are left out. Import it anywhere with `cronhop import`.

### Alerts

When a job starts failing, recovers, or is auto-paused, cronhop shows a desktop notification (macOS, or Linux with `notify-send`) and, if `notify` is set, POSTs JSON to that URL:

```json
{"text": "cronhop: db-backup failed: exit status 1", "content": "…", "job": "db-backup", "status": "failed", "error": "exit status 1"}
```

That works as-is with Slack and Discord webhooks, and with Telegram (`https://api.telegram.org/bot<TOKEN>/sendMessage?chat_id=<ID>`). You get one alert when a job starts failing, not one per failed run.

The daemon picks up config changes within 30 seconds. Paths follow XDG: config in `~/.config/cronhop/`, history and logs in `~/.local/state/cronhop/`.

### History and uptime

Click a job in the dashboard for its page: uptime over 24 hours, 7 days and 30 days, run counts, average duration, last success and failure, a bar of the last 60 runs, the next runs, and its full history. Click any run to see what happened (the check's result and the job's output).

History is kept for 30 days and up to 200 MB by default. Change it in Settings → History, or at the top of the config:

```toml
history_days = 90   # 0 = forever
history_mb   = 500  # 0 = no size limit; over it, the oldest output goes first
```

Skipped runs (condition not met) count neither for nor against uptime.

## Updates

cronhop checks for a new release once a day. When there is one, you get one desktop notification, a banner in the dashboard with the command to update (`brew upgrade cronhop`, or the install script, depending on how you installed it), and an "Update available" item in the menu bar. Check any time with **Settings → Check now**, the menu bar's **Check for updates**, or `cronhop update`.

The check only asks GitHub's public releases API for the latest version number; nothing about you or your jobs is sent. Turn it off in Settings, or with `check_updates = false` at the top of the config.

To install updates by themselves, turn on **Settings → Install updates automatically** (or `auto_update = true`). cronhop then updates the way it was installed: with `brew upgrade` for Homebrew, or, for the install script, by downloading the release, checking it against the release's checksums and replacing its own binary. It waits until no job is running, then restarts. `cronhop update install` does the same once, by hand.

## Security

cronhop runs commands, so it's built to keep control with you:

- The dashboard listens on `127.0.0.1` and needs a token; API calls need a custom header, which blocks cross-site requests.
- Secrets stay in the macOS Keychain or a `0600` file, are filled in only at run time, and are hidden in output. They're never readable through the fleet.
- Fleet machines admit only your Tailscale identity (or names you allow), or exactly one paired controller key over tailcat. No ports are opened.
- Downloads (the install script and auto-update) are checked against the release's SHA-256 checksums.

Found a vulnerability? Please don't open a public issue. See [SECURITY.md](SECURITY.md) for how to report it privately.

## Contributing

Bug reports, ideas and pull requests are welcome. Start with [CONTRIBUTING.md](CONTRIBUTING.md): how to build, test and run cronhop locally, and what makes a change easy to accept. The reasoning behind the design is in [docs/design-log.md](docs/design-log.md).

## License

[MIT](LICENSE). cronhop builds on [Tailscale](https://github.com/tailscale/tailscale) and [tailcat](https://github.com/tailscale/tailcat) (BSD 3-Clause), [fyne systray](https://github.com/fyne-io/systray), [robfig/cron](https://github.com/robfig/cron) and [BurntSushi/toml](https://github.com/BurntSushi/toml).
