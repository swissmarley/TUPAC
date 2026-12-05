# Web dashboard and TupacBar

## Web dashboard

tupacd serves a web dashboard at `/ui/` on its API listeners.

```sh
tupac dashboard            # opens the browser, already signed in
tupac dashboard --print    # prints the one-time URL instead (valid 2 minutes)
```

It shows:

- every node with live telemetry: macOS slots, memory, vCPUs, disk and memory pressure;
- every sandbox of the cluster, with start, stop, sleep, wake and delete;
- per-sandbox details: guest stats, previews with one-click sign-in, live egress rules, an exec
  console and logs;
- a create form with node pinning, queueing and previews;
- the live activity feed;
- the kill switch, for administrators, behind a confirmation.

### Signing in

`tupac dashboard` asks the API for a single-use token and opens `/ui/#t=<token>`. The token sits
in the URL *fragment*, which browsers never send to servers, so it does not end up in logs. The
page exchanges it for a session cookie (`HttpOnly`, `SameSite=Strict`, 12 hours).

From another device, open `https://api.tupac.internal:7443/ui/` (or the controller's address)
and sign in with an API key. Revoking a key ends its dashboard sessions at once.

### Browser security

- Every request authenticated by the session cookie must also carry the `X-Tupac-UI` header.
  Other websites cannot set it, so they cannot drive the API through your browser.
- The page loads no third-party code and runs under a strict Content-Security-Policy.

## TupacBar (menu bar app)

TupacBar puts TUPAC in the macOS menu bar. A release installs it in `/Applications`
(`install.sh`); open it from there. From source:

```sh
make bar                 # builds bin/TupacBar.app (ad-hoc signed, macOS 15+)
open bin/TupacBar.app
```

- The icon shows the connection and cluster health at a glance, and changes when the kill
  switch is engaged or tupacd is unreachable.
- The menu lists each node's macOS slots and memory, and every sandbox with quick actions:
  open preview, sleep, start, stop, copy the ID or a shell command.
- *Open Dashboard* and the kill switch (with a confirmation dialog) are one click away.
- Notifications tell you when a sandbox fails, a node goes down or comes back, or the kill
  switch is engaged. Allow them on first launch.

**Settings.** The API endpoint defaults to `http://127.0.0.1:7443`. Store an API key in the
login Keychain from the settings window; create one with
`tupac key create --name tupacbar --scope admin`. Without a stored key, TupacBar uses
`~/.config/tupac/credentials` and then `$TUPAC_TOKEN`. *Open at login* registers it as a login
item.

To install a source build for good, copy `bin/TupacBar.app` to `/Applications`.
