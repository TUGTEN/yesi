# Operator-facing builder package: the trusted launcher, the pinned KVM image it
# starts, and the executable the daemon's builder_launcher points at.
#
#   import ./nix/builder/package.nix {
#     inherit pkgs nixpkgs;
#     nixpkgsDarwin = nixpkgs-darwin-x64;
#     src = self.outPath;
#   }
#
# `pkgs` must be the native Linux package set: the image and the launcher are
# Linux/KVM only, and internal/guestbuild rejects a non-native target.
{ pkgs, nixpkgs, nixpkgsDarwin, src }:

let
  launcher = pkgs.buildGoModule {
    pname = "yesi-guest-launcher";
    version = "0.1.0-dev";
    inherit src;
    subPackages = [ "cmd/yesi-guest-launcher" ];
    vendorHash = null;
    # The fake guests run in the launcher's deliberately empty environment, so
    # they resolve their absolute helper paths before the environment is built.
    # `nc` must be able to write a unix socket and close it on stdin EOF; the
    # package's own fixture skips those cases if the client cannot.
    nativeCheckInputs = [ pkgs.coreutils pkgs.netcat ];
    checkPhase = ''
      runHook preCheck
      timeout 900 go test -count=1 -mod=vendor -buildvcs=false ./cmd/yesi-guest-launcher/... ./internal/guestbuild/...
      runHook postCheck
    '';
  };

  image = import ./image.nix { inherit pkgs nixpkgs nixpkgsDarwin; };

  # The module provisions this private directory (0700, yesi:yesi). One fixed
  # path makes the launcher's own build lock a host-wide singleton: every yesid
  # instance reaches the same lock file.
  workDir = "/var/lib/yesi/build";
in
assert pkgs.lib.assertMsg pkgs.stdenv.hostPlatform.isLinux
  "the pinned KVM builder package is native Linux only";
# The daemon starts the configured launcher with one JSON job on stdin and an
# empty environment, so the wrapper names every store path itself and does not
# depend on PATH, HOME or a shell profile.
pkgs.writeTextFile {
  name = "yesi-guest-builder";
  destination = "/bin/yesi-guest-builder";
  executable = true;
  meta = {
    description = "Trusted yesi guest build launcher with a pinned native KVM image";
    mainProgram = "yesi-guest-builder";
    platforms = pkgs.lib.platforms.linux;
  };
  text = ''
    #!${pkgs.runtimeShell}
    set -eu
    umask 077
    work=${workDir}
    if [ -L "$work" ] || [ ! -d "$work" ]; then
      echo "yesi-guest-builder: $work must be a provisioned plain directory" >&2
      exit 1
    fi
    exec ${launcher}/bin/yesi-guest-launcher \
      --manifest ${image}/manifest.json --work-dir "$work" "$@"
  '';
}
