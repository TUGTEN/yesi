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

The offline scenario mocks the GitHub API and supplies synthetic signed deliveries. It uses the real native Mac fixture builder and process, SQLite controller and fixture stores, and private Unix control. It does not validate GitHub App credentials, public HTTPS, or Linux isolation.

## Real Mac edge — 2026-12-02

**Passed against GitHub and public Cloudflare HTTPS** using the [live runbook](README.md). Enrollment of `TUGTEN/yesi-dev-notes` did not build. All changes reached protected `main` by PR without bypass.

| Protected-main commit | Result (UTC) |
| --- | --- |
| A `cd57cc79b29ac8276913033c6b19f484dd66e9ae` | 09:32:41, generation 1 ready, `/version` matched. Initially retried on GitHub’s global PAX commit header; recovered from the persisted job after fixing the reader. |
| B `2c4baa5f7b170bd7743f74f25d4d66eefdff11d1` | 09:34:01, generation 2 ready; `/` and `/version` identified B. Anonymous `/notes` returned 401; fixture login returned 200 with migrated data. Both `/admin` routes and an unregistered local Host returned 404. |
| Intentional failure `0d36bf51784ce398137285355063e4b08ab13762` | 09:35:56, exact build wait returned `build_failed` (exit 4). B remained publicly served and ready at generation 2. A readiness wait for A returned `superseded`. |

GitHub redelivered B before the failing push: both attempts returned 202 and `job-2` remained generation 2. The dev connector and daemon were stopped after testing (09:36 UTC); the public endpoint is not an always-on service. This does not verify Nix/Linux, KVM or production releases.
