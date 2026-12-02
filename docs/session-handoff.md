# Session handoff — Mac dev edge, 2026-12-02

**Resume point: Cloudflare login succeeded; provisioning has not started.** On this Mac `~/.cloudflared/cert.pem` exists (0600) and `cloudflared tunnel list` authenticated successfully. Three tunnels were visible, none named `yesi-dev`. Both dev hostnames still returned NXDOMAIN from an authoritative nameserver. No tunnel, DNS record or GitHub push was created in this session. Do not repeat login or ask for an API token.

## What is already done

- Work from `/Users/tug/PPRO/yesi`, branch `main`. Implementation commit `0499ce9` integrates the Mac lanes; the yesi repo has no remote configured. The retained lane worktrees are not pending merges. New delegation, if needed: operator requested `openai-codex/gpt-6.1-terra`.
- The [offline evidence](../test/live/evidence.md) covers actual Mac builds/activation, signed synthetic deliveries, SQLite migration, exact waits and failed-build isolation. GitHub API responses were mocked. The live gate is still **not run**; Linux/KVM and production releases are separate later milestones.

## Next: provision the dev edge

The operator explicitly approved **only** `yesi-dev-hooks.0kv.in` and `yesi-dev-notes.0kv.in` on a dedicated dev tunnel. Do not touch `*.0kv.in`, existing unrelated tunnels, or production records. Use the installed `cloudflared`; setup should be one-time, not part of each push.

1. Recheck `cloudflared tunnel list` before mutation. If no dedicated dev tunnel has since been identified or created, run `cloudflared tunnel create yesi-dev`. Record the UUID and credentials **path**, never the credentials. If a same-name tunnel exists, verify ownership/purpose before reusing it.
2. Outside Git, create a private `~/.config/yesi-dev/cloudflared.yml` (0600) with `tunnel: <UUID>`, `credentials-file: <absolute path to UUID.json>`, and the exact [ingress fragment](../infra/cloudflare/dev-ingress.yml). Validate with `cloudflared tunnel --config "$HOME/.config/yesi-dev/cloudflared.yml" ingress validate`. Keep the account certificate and connector credentials out of logs and commits.
3. For each approved name, use `cloudflared tunnel route dns <UUID> <hostname>`. Do not use overwrite flags. Stop on a collision rather than replacing a record. Verify DNS for each name; DNS alone does not prove a healthy origin.
4. Start the connector once the intended `yesid` process owns the two loopback listeners. Use the [live runbook](../test/live/README.md) for startup and verification. The connector needs to keep running to serve traffic; yesi itself does not need Cloudflare management credentials.

## Remaining input and acceptance test

The operator chose an **existing GitHub dev setup**. Ask for the disposable fixture repo (`Owner/Repo`), GitHub App and installation IDs, and local file paths for the App private key and matching webhook secret. Do not request secret values. The repo ID can be looked up once the repo is identified. Generate a separate fixture-login password locally if needed. Do not select an arbitrary repo, create an App, weaken branch protection or force-push.

Follow [test/live/README.md](../test/live/README.md): verify the App subscription and protected `main`, approve exact reviewed fixture trees, enroll without building, then push/merge A and B. Wait for B's actual protected-main SHA and verify that `https://yesi-dev-notes.0kv.in/version` returns exactly that SHA and anonymous `/notes` returns 401. Record sanitized evidence. A local passing test, DNS resolution, or a healthy connector is **not** a substitute for that real push.
