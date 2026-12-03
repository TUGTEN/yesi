# Build-time check for the packaged runtime image. It does not boot KVM; it
# proves the pinned runner and image.json self-description match the supervisor
# contract. A real guest boot remains a separate gate.
{ pkgs, image }:
pkgs.runCommand "yesi-runtime-image-check" { nativeBuildInputs = [ pkgs.jq ]; } ''
  test -x ${image}/bin/run-yesi-runtime-vm
  jq -e '
    .version == 1 and
    .agent_version == 1 and
    (.cores > 0) and (.memory_mib > 0) and (.system_disk_mib >= 512) and
    (.system | type == "string") and
    .volume_mount == "/var/lib/yesi-app" and
    .agent == "/run/current-system/sw/bin/yesi-guest-runtime"
  ' ${image}/image.json > /dev/null
  touch $out
''
