# Security policy

## Reporting a vulnerability

Please report security problems privately, not in a public issue:

- Use GitHub's **[Report a vulnerability](https://github.com/h4ux/cronhop/security/advisories/new)** form (Security tab → Advisories).

Include what you found, how to reproduce it, and the version (`cronhop version`). You'll get an answer within a few days. Once a fix is released, the advisory is published with credit to you, unless you'd rather not be named.

## Supported versions

Only the latest release gets security fixes. Turn on **Settings → Install updates automatically** (or `auto_update = true`) to always run it.

## What's in scope

cronhop runs commands on your machines, so anything that lets someone else run, read or change something they shouldn't is in scope, for example:

- Reaching the dashboard or API without the token, or from another website (CSRF, DNS rebinding).
- Getting into a fleet machine without being its owner, an allowed Tailscale login or tag, or its paired controller.
- Reading secret values: from the config, logs, run output, exports, or through the fleet.
- Tampering with downloads (install script, auto-update) or with the status page.

The status page (`status_page = true`) is public by design and shows only job names and results.
