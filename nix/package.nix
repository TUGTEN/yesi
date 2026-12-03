{ lib, buildGoModule, src, releaseVersion ? "0.1.0-dev", revision ? "unknown" }:

let
  knownRevision = builtins.match "[0-9a-f]{40}" revision != null;
  development = releaseVersion == "0.1.0-dev" && (revision == "unknown" || knownRevision);
  release = knownRevision
    && builtins.match "(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)(\\+[0-9A-Za-z-]+(\\.[0-9A-Za-z-]+)*)?" releaseVersion != null;
  buildinfo = "github.com/yesi-dev/yesi/internal/buildinfo";
in
assert lib.assertMsg (development || release)
  "Use the development defaults or an explicit release version and full lowercase revision";
buildGoModule {
  pname = "yesi";
  version = releaseVersion;
  inherit src;
  subPackages = [ "cmd/yesi" "cmd/yesid" ];
  vendorHash = null;
  env.CGO_ENABLED = "1";
  ldflags = [
    "-X ${buildinfo}.version=${releaseVersion}"
    "-X ${buildinfo}.revision=${revision}"
  ];
  # buildGoModule already sets GOFLAGS (-mod=vendor, -trimpath) and forwarding a GOFLAGS
  # argument duplicates that env entry, which fails evaluation. Add the VCS stamping
  # suppression in the build phase instead, keeping the flag and the reproducibility.
  preBuild = ''
    export GOFLAGS="$GOFLAGS -buildvcs=false"
  '';
  checkPhase = ''
    runHook preCheck
    go test -mod=vendor -buildvcs=false ./...
    runHook postCheck
  '';
}
