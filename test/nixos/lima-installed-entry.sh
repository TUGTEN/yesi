#!/usr/bin/env bash
# In-guest entry for test/nixos/run-installed-local.sh. Runs as root inside the
# disposable NixOS Lima controller: build the installed node from the reviewed
# checkout with the locked flake nixpkgs, verify the built system keeps the
# guest's admin path, activate it with its own switch-to-configuration, then run
# the installed lane's acceptance script against that installed service.
set -euo pipefail
# Transient units start with systemd's minimal PATH; use the NixOS login
# order, keeping the setuid wrappers ahead of the system profile (sudo lives in
# /run/wrappers/bin, the profile only has a non-setuid symlink).
export PATH="/run/wrappers/bin:/run/current-system/sw/bin:/run/current-system/sw/sbin${PATH:+:$PATH}"

usage() {
  printf '%s\n' 'usage: lima-installed-entry.sh <checkout> <quick|full>' >&2
  exit 2
}
die() { printf 'lima-installed-entry: %s\n' "$*" >&2; exit 1; }
phase() { printf '== phase %s at %s\n' "$1" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"; }

(( $# == 2 )) || usage
checkout=$1
mode=$2
case $mode in quick|full) ;; *) usage ;; esac
[[ $(id -u) == 0 ]] || die 'must run as root inside the disposable controller'
[[ $(uname -m) == aarch64 ]] || die "the installed controller must be aarch64, not $(uname -m)"
[[ -c /dev/kvm ]] || die 'the installed controller must expose /dev/kvm for native builder and runtime guests'
[[ $checkout == /tmp/yesi-installed.* && -d $checkout ]] || die "unexpected checkout $checkout"

base=$checkout/test/nixos/lima-installed-base.nix
node=$checkout/test/nixos/installed-node.nix
acceptance=$checkout/test/nixos/installed-acceptance.py
for path in "$base" "$node" "$acceptance" "$checkout/flake.nix" "$checkout/flake.lock"; do
  [[ -f $path ]] || die "missing $path (installed lane fixture interface)"
done

admin=${YESI_INSTALLED_ADMIN_USER:-}
[[ $admin =~ ^[a-z_][a-z0-9_-]*$ ]] || die 'YESI_INSTALLED_ADMIN_USER must name the Lima admin user'
account=$(getent passwd "$admin") || die "unknown Lima admin user $admin"
IFS=: read -r _ _ admin_uid _ _ admin_home _ <<<"$account"
[[ -n ${admin_home:-} && -f $admin_home/.ssh/authorized_keys ]] || die "missing SSH key file for $admin"

work=$(mktemp -d /run/yesi-installed.XXXXXXXX)
trap 'rm -rf "$work"' EXIT
config=$work/system.nix
# The system and the node packages both come from the checkout's locked flake
# input, never from an ambient channel.
cat >"$config" <<EOF
let
  system = "aarch64-linux";
  flake = builtins.getFlake "path:$checkout";
  nixpkgs = flake.inputs.nixpkgs.outPath;
  pkgs = import nixpkgs { inherit system; };
  node = import $node {
    inherit pkgs;
    yesiPackage = flake.packages.\${system}.default;
    builderPackage = flake.packages.\${system}.installed-builder;
    runtimePackage = flake.packages.\${system}.installed-runtime;
  };
  admin = {
    users.users.$admin = {
      uid = $admin_uid;
      group = "users";
      home = "$admin_home";
      createHome = false;
      shell = "\${pkgs.bashInteractive}/bin/bash";
      extraGroups = [ "wheel" ];
      openssh.authorizedKeys.keyFiles = [ "$admin_home/.ssh/authorized_keys" ];
    };
  };
in
(import (nixpkgs + "/nixos/lib/eval-config.nix") {
  inherit system pkgs;
  modules = [ $base node admin ];
}).config.system.build.toplevel
EOF

phase "build $mode"
nix-build "$config" -o "$work/system"
system=$(readlink -f "$work/system")
[[ -x $system/bin/switch-to-configuration ]] || die "$system has no switch-to-configuration"

# Refuse to activate a system that would lock the host out of the guest or that
# does not contain the installed controller unit.
[[ -s $system/etc/ssh/authorized_keys.d/$admin ]] || die "new system drops the Lima admin key for $admin"
grep -Fq 'HostKey /etc/ssh/ssh_host_ed25519_key' "$system/etc/ssh/sshd_config" ||
  die 'new system does not keep the guest SSH host key'
grep -Eq '^[^ ]+ / ' "$system/etc/fstab" || die 'new system does not keep the guest root filesystem'
[[ -e $system/etc/systemd/system/yesi.service ]] || die 'new system does not contain yesi.service'

phase activate
# Same activation call as nixos-rebuild test: the built system's own script,
# without touching the boot loader.
if ! NIXOS_INSTALL_BOOTLOADER=0 "$system/bin/switch-to-configuration" test; then
  # Capture the packaged supervisor's startup refusal before deleting the VM.
  # Do not dump the environment, config, credentials or guest console.
  journalctl -b -u yesi-runtime.service -o cat --no-pager --grep='yesi-guest-runtime:' -n 8 >&2 || true
  die 'test activation failed; acceptance has not run'
fi
[[ $(readlink -f /run/current-system) == "$system" ]] ||
  die 'activation did not switch /run/current-system to the built system'
systemctl is-active --quiet sshd || die 'sshd is not active after activation'
# This runner switches a live Lima image. Preserve existing admin sessions,
# but have the listener re-read the activated settings before role-key login.
# A config-file check is not an auth check: the real CLI below must still pass.
systemctl show sshd -p ExecMainStartTimestamp -p MainPID
sshd -t
systemctl reload sshd || die 'could not reload sshd after activation'
systemctl is-active --quiet sshd || die 'sshd did not remain active after reload'
runuser -u "$admin" -- sudo -n true || die "Lima admin $admin lost passwordless sudo after activation"
printf 'admin path kept: sshd active, %s authorized and able to sudo\n' "$admin"

phase "fixture readiness"
fixture_config=/run/yesi-fixture/acceptance-config.json
for _ in $(seq 1 300); do
  [[ -r $fixture_config ]] && break
  sleep 2
done
if [[ ! -r $fixture_config ]] || ! systemctl is-active --quiet yesi-fixture-setup.service; then
  systemctl status --no-pager yesi-fixture-setup.service >&2 || true
  die 'yesi-fixture-setup.service did not provision /run/yesi-fixture'
fi

phase "acceptance $mode"
cd "$checkout"
python3 test/nixos/installed-acceptance.py --local "--$mode"
printf 'YESI_INSTALLED_RESULT=pass mode=%s\n' "$mode"
