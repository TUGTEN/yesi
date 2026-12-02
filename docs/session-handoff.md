# Session handoff — Mac dev edge, 2026-12-02

**Resume point: the real GitHub → Cloudflare → Mac push gate passed.** See the [live evidence](../test/live/evidence.md#real-mac-edge--2026-12-02). Local dev services have been stopped. No Cloudflare login or DNS provisioning is needed.

**Current resume point:** use the [staging implementation handoff](staging-implementation-handoff.md) to finish the dashboard baseline, implement `yesi update`, and build the Linux service and guest adapters. The [dashboard evidence](review/index.html) is offline; the [named-host tests](nixos-deployment-test.md) have not run.

## What is already done

- Work from `/Users/tug/PPRO/yesi`, branch `main`. Implementation commit `0499ce9` integrates the Mac lanes; `origin/main` is now published at `TUGTEN/yesi` (public), verified at `fa3141e`. The retained lane worktrees are not pending merges. New delegation, if needed: operator requested `openai-codex/gpt-6.1-terra`.
- Both the offline Mac scenario and the real protected-main deployment passed. Linux/KVM and production releases are separate, untested milestones.

## Provisioned dev edge (2026-12-02 05:16 UTC)

- Dedicated tunnel `yesi-dev`: `2d3ee60b-fa89-430e-ad17-f95701877be2`. Credentials path: `~/.cloudflared/2d3ee60b-fa89-430e-ad17-f95701877be2.json` (0400).
- `~/.config/yesi-dev/cloudflared.yml` (0600) passed ingress validation. Rule checks matched the hook path to loopback port 18080, hook `/admin` to the 404 fallback, and notes `/version` to loopback port 18081.
- Created only `yesi-dev-hooks.0kv.in` and `yesi-dev-notes.0kv.in` without overwrite. Cloudflare confirmed both CNAME routes to this UUID; authoritative DNS returned A records for both. The wildcard and unrelated tunnels were not changed.
- Start the connector only once the intended `yesid` owns both listeners. Follow the [live runbook](../test/live/README.md); DNS does not demonstrate origin health.

## Live run and next milestone

`yesi-yesi` was verified as installed only on `TUGTEN/yesi-dev-notes`. Config and secrets remain outside Git. Three reviewed fixture variants were allowlisted, and PRs #1–3 were merged normally into protected `main`. The fixture repo is intentionally at a failing-test revision after the isolation check; B was the last healthy deployment. Details and actual merge SHAs are in the live evidence.

The local services were stopped after verification. Do not interpret an inactive dev tunnel as a deployment regression. No records or credentials were removed. The next milestone is always-on, isolated Linux/KVM staging; server work was deferred pending operator selection of a host.
