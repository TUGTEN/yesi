{ lib, buildGoModule, src, revision ? "unknown" }:

# Packaged private runtime supervisor and guest agent. `serve` runs in the
# separate yesi-runtime.service on the host; `agent` is installed into the
# pinned guest image and invoked only through the restricted qemu-guest-agent.
buildGoModule {
  pname = "yesi-guest-runtime";
  version = "0.1.0-dev";
  inherit src;
  subPackages = [ "cmd/yesi-guest-runtime" ];
  vendorHash = null;
  env.CGO_ENABLED = "0";
  ldflags = [ "-X github.com/yesi-dev/yesi/internal/buildinfo.revision=${revision}" ];
  checkPhase = ''
    runHook preCheck
    go test -mod=vendor -buildvcs=false ./internal/guestruntime/...
    runHook postCheck
  '';
}
