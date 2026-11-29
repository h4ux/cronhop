# Contributing to cronhop

Thanks for helping. Bug reports, ideas, docs fixes and code are all welcome.

## Before you start

- **Bugs:** open an issue with what you did, what you expected, what happened, and `cronhop version`. Leave out tokens, hostnames and anything private.
- **Features:** open an issue first to talk it through. cronhop tries to stay small: one binary, no database, nothing to install on servers. [docs/design-log.md](docs/design-log.md) explains past decisions and what's deliberately left out.
- **Security problems:** don't open an issue; see [SECURITY.md](SECURITY.md).

## Build and run

You need [Go](https://go.dev/dl/) (the version in `go.mod`). On macOS the menu bar needs the Xcode command line tools; on Linux, cgo and the usual GTK/AppIndicator headers for the tray.

```sh
git clone https://github.com/h4ux/cronhop && cd cronhop
go build -o cronhop .
./cronhop daemon --web 127.0.0.1:8787     # scheduler + dashboard, in the foreground
./cronhop web-token                       # the dashboard's token
```

To try things without touching your real setup, point cronhop at throwaway folders:

```sh
export XDG_CONFIG_HOME=$PWD/.dev/config XDG_STATE_HOME=$PWD/.dev/state CRONHOP_SECRETS=file
```

The dashboard is one file, `web/index.html`, embedded in the binary: rebuild and reload to see changes.

## Tests

```sh
go vet ./...
go test -race ./...
```

Some tests need something real and only run when asked:

| Test | Turn it on with |
| --- | --- |
| SSH jobs against a real server | `CRONHOP_SSH_TEST=ssh://user@host:port` |
| The fleet over tailcat's public relays | `CRONHOP_TAILCAT_TEST=1` |
| The macOS Keychain | `CRONHOP_TEST_KEYCHAIN=1` |

## Pull requests

- Keep a change to one thing, with a test for new logic.
- Match the code around it: plain Go, the standard library first, no new dependency for a few lines.
- Write user-facing text plainly, in sentence case.
- Update the README (and the design log for a design decision) when behavior changes.
- CI runs vet, the race tests and a real SSH test on Linux and macOS; it needs to pass.

By contributing you agree that your work is released under the [MIT License](LICENSE). Please follow the [code of conduct](CODE_OF_CONDUCT.md).
