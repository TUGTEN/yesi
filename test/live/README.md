# Mac dev edge: real GitHub push to Cloudflare

**Live gate: [passed on 2026-12-02](evidence.md#real-mac-edge--2026-12-02).** The local app is a trusted native fixture, not a sandbox or a Linux artifact. Reviewed source runs with the daemon user’s filesystem privileges; use synthetic data, a dedicated test login if possible, and no production credentials accessible to it.

## Prerequisites and offline checks

Use an existing dedicated GitHub App installed on the disposable fixture repository and a separate named Cloudflare Tunnel. The App needs read-only **Contents** and **Metadata**, `push` and `release` subscriptions, and an active webhook at `https://yesi-dev-hooks.0kv.in/github/webhook`. The configured repository must not be a fork; its `main` must already be protected. Do not bypass branch rules. The Mac mode records releases as blocked and does not activate production.

Both explicit DNS records, `yesi-dev-hooks.0kv.in` and `yesi-dev-notes.0kv.in`, must resolve to the dev tunnel. Never change the production wildcard. Keep the tunnel credentials/config, GitHub private key, webhook secret and fixture login out of Git, logs, and the Nix store.

From the yesi checkout:

```sh
mkdir -p bin
go build -mod=vendor -o bin/ ./cmd/yesi ./cmd/yesid
python3 -B -m unittest discover -s test/live -p 'test_*.py' -v
cloudflared tunnel --config infra/cloudflare/dev-ingress.yml ingress validate
YESI_TEST_OFFLINE_MAC=1 go test -count=1 -timeout=9m -v ./cmd/yesid -run '^TestOfflineMacProtectedPush$'
```

The Python check simulates routing. The Go test supplies signed deliveries and a fake GitHub API, but uses the actual Mac builder, fixture service, database, activation and local control transport. Neither proves live GitHub delivery or public HTTPS.

## Prepare and approve the exact fixture source

From the disposable repo, copy [the fixture tree](../../examples/notes) as the root of the first reviewed commit A, including its lockfile and vendor directory. Create B from A using `./variants/apply.sh B`. The fixtures automatically seed synthetic notes and B transforms a row. Prepare the failing-test variant from A independently (`./variants/apply.sh failing-test`). Keep the same clean tracked content as reviewed; extra commit-tracked files change the digest.

For each approved commit **before** submitting it to protected main, use its Git export rather than its working directory:

```sh
scratch=$(mktemp -d)
git archive --format=tar REVIEWED_COMMIT | tar -xf - -C "$scratch"
/absolute/path/to/yesi/bin/yesid source-digest "$scratch"
rm -r "$scratch"
```

Create a private config file (0600) outside the checkout. Use the canonical GitHub `Owner/Repo` case, numeric repo/App/installation IDs, absolute paths and the actual reviewed digests. For example:

```json
{
  "state_dir": "/Users/operator/.yesi-dev",
  "github_app_id": 123,
  "repository": { "id": 456, "installation_id": 789, "name": "Owner/Repo" },
  "github_private_key_file": "/Users/operator/.config/yesi-dev/github-app.pem",
  "webhook_secret_file": "/Users/operator/.config/yesi-dev/webhook-secret",
  "fixture_password_file": "/Users/operator/.config/yesi-dev/notes-password",
  "approved_source_digests": ["sha256:<A-digest>", "sha256:<B-digest>"]
}
```

Use a short dedicated state path for the Unix sockets. The two secrets must differ and each single-line secret must be at least 24 bytes. Secret files must be 0600 or stricter, no symlinks. Changing the allowlist requires restarting the Mac daemon; prepare A/B and the negative fixtures up front so ordinary pushes can be tested without restarting. File access under the daemon UID is still possible from trusted fixture code.

Put the committed [ingress fragment](../../infra/cloudflare/dev-ingress.yml) into the local tunnel config with the existing `tunnel` UUID and `credentials-file` path. Start the daemon and then the tunnel:

```sh
/absolute/path/to/yesi/bin/yesid serve-dev --config "$HOME/.config/yesi-dev/config.json"
# In another terminal:
cloudflared tunnel --config "$HOME/.config/yesi-dev/cloudflared.yml" run
```

The daemon binds only `127.0.0.1:18080` (hook) and `127.0.0.1:18081` (app), checks the exact Host, and serves control only on private Unix sockets. No dashboard or control port should be routed. Do not enable caching for either dev origin.

## Run the live gate

Set `YESI=/absolute/path/to/yesi/bin/yesi` and `STATE` to the configured state path. From the disposable fixture repository, enroll and confirm no build yet:

```sh
"$YESI" enroll notes --socket "$STATE/admin.sock" --json
"$YESI" status notes --socket "$STATE/observer.sock" --json
```

1. Push or merge A through the repo’s protected-main workflow. Wait for the **actual full protected-main SHA**, not a PR branch or a pre-squash SHA.
2. Repeat with reviewed B. Set `REV` to B’s full protected-main SHA and run:

   ```sh
   "$YESI" wait build notes --socket "$STATE/observer.sock" --commit "$REV" --json
   "$YESI" wait ready notes --socket "$STATE/observer.sock" --env staging --commit "$REV" --json
   curl -fsS https://yesi-dev-notes.0kv.in/version | jq -e --arg rev "$REV" '.commit == $rev'
   ```

   `https://yesi-dev-notes.0kv.in/` and `/version` both show the commit. The ready receipt must describe the fresh staging generation, not just the available artifact.
3. Check that anonymous `/notes` returns 401. Use `curl -fsS -u fixture https://yesi-dev-notes.0kv.in/notes` to prompt for the password without placing it on the command line. Expect the synthetic migrated row. Check `/admin` on both hostnames returns 404; a request with an unregistered Host to the local origin must also return 404. Use `cloudflared … ingress rule` to verify the catch-all locally; do not create ad hoc public routes.
4. Redeliver a push from GitHub’s App delivery UI and check staging’s activation generation did not change. Push an approved failing-test variant with the same protected-main rules; expect its exact build wait to fail while `/version` still shows B. An old ready wait superseded by a subsequent desired revision must not report success for a new process. Inspect safe logs with `"$YESI" logs notes --env staging --socket "$STATE/observer.sock" --json`.

Record only the actual main SHAs, sanitized delivery IDs/results, timestamps, generation, status codes and outcomes. DNS or credential access missing means **not run**; a wrong SHA, unauthenticated notes access or unreachable app is not a pass. On completion, stop the daemon and tunnel and clean up only disposable resources with operator approval. No live changes are authorized by the offline test.
