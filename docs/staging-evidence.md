# Notes deployment evidence

A passing deployment requires an exact commit from `/version` and the expected data from authenticated `/notes`. A queued webhook or a healthy unit is not enough. A failed build must leave the last good commit and data available.

| Boundary | Recorded result | What it does not prove |
| --- | --- | --- |
| [Mac dev edge](../test/live/evidence.md#real-mac-edge--2026-12-02) | Real GitHub delivery and HTTPS passed on 2026-12-02 for the trusted native fixture. | Linux guest isolation or current tunnel status. |
| [Linux adapter scenario](../test/nixos/README.md) | Disposable ARM64 upgrade, failed build and recovery passed with a test controller. | Packaged service behavior. |
| [Installed ARM64 service](installed-guests.md) | Quick acceptance at `25bbc37` on 2026-12-04 built and served A. Anonymous Notes access returned 401. Authenticated write and readback passed. | Upgrade or recovery under the installed service. |
| Private x86-64 staging | The operator recorded a signed loopback deployment, backup and planned reattach of A at controller `7293088`. | Real GitHub delivery to Linux, restore, or unattended reboot recovery. |

## Separate live verification

Keep the Notes app private. With operator approval, verify a real protected-branch push against the [live acceptance runbook](nixos-deployment-test.md). Correlate its delivery ID, merge commit and active receipt with the HTTP response. Test a new migration against retained data, then a failing build. Do not rerun the initial deployment or infer current host state from an earlier result.

The installed CLI update check, controller upgrades, production promotion and off-host restore are separate from these deployment tests.
