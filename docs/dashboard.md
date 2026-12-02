# yesi dashboard

`yesi dashboard` opens a private, read-only home for your apps. See staging and production status side by side and select an app to see full commits, readiness probes, artifact digest, and any reported failure. Enrollment stays in the CLI; deployments stay in GitHub. The browser has no operator actions.

## Try it without a daemon

From the repo root:

```sh
go run -mod=vendor ./cmd/yesi dashboard --demo
```

Open the loopback URL printed in your terminal. Select an app to see its details, or use **All apps** to return. Demo data is labeled and does not touch sockets. Press Ctrl+C to stop. Keep the printed URL private, and don't publish or forward the local port.

## View your own apps

List each app slug and its **local observer socket** in a JSON file. The socket paths must be absolute. Use your actual paths in place of these examples:

```json
{
  "apps": [
    {"app": "notes", "socket": "/path/to/notes-state/observer.sock"},
    {"app": "site", "socket": "/path/to/site-state/observer.sock"}
  ]
}
```

Save this as `dashboard.json` and start the dashboard with:

```sh
go run -mod=vendor ./cmd/yesi dashboard --config dashboard.json
```

Without `--config`, yesi reads `~/Library/Application Support/yesi/dashboard.json` on macOS, or `$XDG_CONFIG_HOME/yesi/dashboard.json` on Linux (`~/.config/yesi/dashboard.json` if unset). A missing default file opens an empty overview. Restart the dashboard to reload the inventory. It accepts up to 32 uniquely named apps; sockets that are offline can stay in the file.

The dashboard shows every app in this inventory. The current daemon serves one configured app, so there is no automatic discovery. The dashboard queries the existing `Status` verb on the specified sockets; no admin socket is required. Refresh for a new snapshot. **Observer unavailable** means yesi could not read that app's status, not that the app is down. **Not ready** means an actual observation reported that it was not ready. A build failure for the desired revision can coexist with a ready serving revision.

For a direct one-app view, `yesi dashboard notes --socket /path/to/notes-state/observer.sock` still works.
