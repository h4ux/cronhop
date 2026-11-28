<p align="center"><img src="assets/wordmark.svg" width="260" alt="cronhop"></p>

# cronhop

Fast, light cron for your machine **and** your servers. One small Go binary, for macOS and Linux.

- Run jobs **locally**, over **SSH** (it uses your `~/.ssh/config`, agent and jump hosts; nothing to install on the server), or as **HTTP** calls.
- **Import** existing crontabs from a file, a URL, a pipe, or a server's `crontab -l`.
- Handles sleep: a run missed while your laptop slept is done once on wake, or skipped (`on_missed`).
- Alerts on failure and recovery: desktop notification plus Slack, Discord, Telegram or any webhook.
- History and logs as plain files you can grep.
- Three ways to use it: a **menu bar app** (macOS, Linux desktops), a **web UI**, and a **CLI**.

## Install

### Homebrew (macOS and Linux)

```sh
brew install h4ux/cronhop/cronhop
brew services start cronhop     # keep it running: menu bar app on macOS, scheduler on Linux
```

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
- Options: `--no-service` (binary only), `--version v0.1.0`.
- Or build it yourself: `go install github.com/h4ux/cronhop@latest` (on macOS this needs Xcode command line tools for the menu bar).

Remove the service with `cronhop uninstall` (your config and history are kept).

## Dashboard and menu bar

On macOS, `brew services start cronhop` (or the install script) runs the menu bar app. Click the grid icon:

- **Open cronhop…** opens the dashboard in your browser: create, edit and delete jobs, with a live preview of the next run times; import a crontab by pasting it, from a URL, or from a server over SSH; run now, pause and resume; run history and each run's output; settings for alerts, with a test button.
- Each job shows its status (✓ ok, ✗ failed, ● running, ⏸ paused). Its submenu has Run now, Pause/Resume, Show last log and its 5 most recent runs.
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

Jobs that come from a URL or a pipe are added with `paused = true`, so you can review them before they run.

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

### Alerts

When a job starts failing, recovers, or is auto-paused, cronhop shows a desktop notification (macOS, or Linux with `notify-send`) and, if `notify` is set, POSTs JSON to that URL:

```json
{"text": "cronhop: db-backup failed: exit status 1", "content": "…", "job": "db-backup", "status": "failed", "error": "exit status 1"}
```

That works as-is with Slack and Discord webhooks, and with Telegram (`https://api.telegram.org/bot<TOKEN>/sendMessage?chat_id=<ID>`). You get one alert when a job starts failing, not one per failed run.

The daemon picks up config changes within 30 seconds. Paths follow XDG: config in `~/.config/cronhop/`, history and logs in `~/.local/state/cronhop/` (the last 50 logs are kept per job).

## License

MIT
