# Offline NixOS update fixture

The fixture replaces the module's service executable with a labeled synthetic
Python daemon and writes a synthetic app receipt. It tests the installed normal
CLI and read-only update behavior, not the real controller or guest isolation.
The VM creates its own CA certificate and maps api.github.com to loopback; it
must never contact GitHub. The package must be built with release version 1.4.2
and a deterministic full revision.

Proposed flake integration (Linux systems only):

```nix
nixosModules.default = import ./nix/module.nix;
checks.${system}.staging-update-vm = import ./test/nixos/staging-update-vm.nix {
  inherit pkgs;
  yesiPackage = pkgs.callPackage ./nix/package.nix {
    src = ./.; releaseVersion = "1.4.2";
    revision = "0123456789012345678901234567890123456789";
  };
};
```

Alternative direct test call: `import ./test/nixos/staging-update-vm.nix { inherit pkgs yesiPackage; }`.
On a Linux Nix runner: `nix build .#checks.x86_64-linux.staging-update-vm -L`.
