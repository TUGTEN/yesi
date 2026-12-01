# yesi: design background

**Implementation starts at [the v1 spec](implementation-plan.md).** It supersedes the early options discussion. The [Go-on-Nix guide](go-on-nix.md) contains the application flake example.

## Why build it?

- [Kamal](https://kamal-deploy.org/docs/commands/deploy/) is an existing CLI for image-based deployment over SSH.
- [Dokku](https://dokku.com/docs/deployment/methods/git/) supports git-push deployment and [persistent storage](https://dokku.com/docs/advanced-usage/persistent-storage/).
- [Coolify](https://coolify.io/docs/applications/sources/github/auto-deploy) is the closest ready-made GitHub auto-deploy/dashboard option, including [preview deployments](https://coolify.io/docs/applications/deployments/preview-deployments).

Choose yesi for on-server locked-flake builds, Docker-free NixOS [microVMs](https://microvm-nix.github.io/microvm.nix/), SSH control, explicit SQLite migration rehearsals and release-based production promotion. Native [NixOS containers](https://nixos.org/manual/nixos/stable/#ch-containers) share the host kernel; [Microsandbox](https://github.com/superradcompany/microsandbox) is an alternative microVM runtime, not a v1 dependency. No separate Caddy or per-project yesi manifest is required.

## Reference material for implementers

- [GitHub App webhook signature validation](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries)
- [Cloudflare Tunnel ingress configuration](https://developers.cloudflare.com/tunnel/advanced/local-management/configuration-file/)
- [microvm.nix configuration](https://microvm-nix.github.io/microvm.nix/options.html) and [volume versus file sharing](https://microvm-nix.github.io/microvm.nix/shares.html)
- [SQLite online backup](https://sqlite.org/backup.html)
- [Nix Go packaging](https://nixos.org/manual/nixpkgs/stable/#sec-language-go)
