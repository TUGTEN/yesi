# Dev verification — 2026-12-01

Platform: Darwin arm64, Go 1.27.3, cloudflared 2026.10.5.

| Gate | Result |
| --- | --- |
| Root Go race tests and `go vet` | Passed |
| Standalone fixture race tests, including a committed WAL row in the SQLite online backup | Passed |
| Offline Mac push scenario | Passed in 106 s: signed A and B deliveries, exact build and ready waits, public commit, migrated synthetic data behind fixture login, duplicate suppression, failed build preserving B |
| Local Cloudflare rules | Simulated routing test passed; cloudflared validated the template and selected the 404 rule for `/admin` on the hook host and an unregistered host |
| Real GitHub push to Cloudflare HTTPS | **Not run.** Both dev hostnames returned NXDOMAIN; dedicated repo/App/tunnel configuration was not supplied. Nothing was pushed or changed on GitHub or Cloudflare. |
| Nix, real restricted SSH, Linux/KVM, production releases and data recovery | Not exercised |

The offline scenario mocks the GitHub API and supplies synthetic signed deliveries. It uses the real native Mac fixture builder and process, SQLite controller and fixture stores, and private Unix control. It does not validate GitHub App credentials, public HTTPS, or Linux isolation. See the [live runbook](README.md) for the next gate.
