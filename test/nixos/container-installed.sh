#!/usr/bin/env bash
# Boot test/nixos/container-installed.nix as a systemd-nspawn container on a
# disposable Linux host that has nix, systemd-nspawn and nixos-enter, and check
# the installed yesid boundary from inside the guest.
#
# This is the RED entry point: the node configures absent guest builder and
# runtime launchers, so the protected push must stop at the first missing guest
# step after real enrollment, observer reads and a signature-verified delivery.
#
# Isolation: the container has its own /etc, /run and /var in a private work
# directory, no network interface besides loopback (--private-network), and the
# host /nix/store mounted read-only. Nothing is written outside the work
# directory, no host service is touched, no home or controller state is mounted.
#
# Usage, on the host:
#   sudo bash test/nixos/container-installed.sh --source <checkout with this file>
# On the disposable ARM64 Lima VM used for this work:
#   LIMA_HOME="$HOME/.local/state/yesi-local/lima" \
#     limactl shell yesi-local -- sudo bash /tmp/yesi/src/test/nixos/container-installed.sh \
#       --source /tmp/yesi/src
set -euo pipefail

usage() {
  sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'
}

die() { printf 'container-installed: %s\n' "$*" >&2; exit 1; }

source=
target=aarch64-linux
boot_timeout=480
build_timeout=2400

while [ $# -gt 0 ]; do
  case "$1" in
    --source) source=${2:?missing source}; shift 2 ;;
    --target) target=${2:?missing target}; shift 2 ;;
    --boot-timeout) boot_timeout=${2:?missing boot timeout}; shift 2 ;;
    --build-timeout) build_timeout=${2:?missing build timeout}; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; die "unknown argument: $1" ;;
  esac
done

[ -n "$source" ] || { usage >&2; die "--source is required"; }
[ "$(id -u)" = 0 ] || die "run as root: systemd-nspawn needs to create the container"
for tool in nix systemd-nspawn nixos-enter timeout unshare; do
  command -v "$tool" >/dev/null || die "missing $tool"
done
source=$(cd "$source" && pwd -P)
[ -f "$source/test/nixos/container-installed.nix" ] || die "no container-installed.nix under $source"
[ -f "$source/nix/module.nix" ] || die "no nix/module.nix under $source"
case "$target" in aarch64-linux|x86_64-linux) ;; *) die "invalid Linux target";; esac
[[ "$source" =~ ^/[a-zA-Z0-9_./-]+$ ]] || die "unsafe source path"
[[ "$boot_timeout" =~ ^[1-9][0-9]{0,3}$ && "$build_timeout" =~ ^[1-9][0-9]{0,3}$ ]] || die "invalid time bounds"

# Host paths that this check must leave exactly as it found them.
host_state() {
  local path
  for path in /var/lib/yesi /var/lib/yesi-red /run/yesi-fixture; do
    if [ -e "$path" ]; then
      stat -c '%n inode=%i mtime=%Y size=%s' "$path"
    else
      printf '%s absent\n' "$path"
    fi
  done
}
before_host_state=$(host_state)

work=$(mktemp -d /tmp/yesi-container-installed.XXXXXX)
chmod 0700 "$work"
root=$work/root
machine=yesi-container-installed
nspawn_pid=

cleanup() {
  set +e
  if [ -n "$nspawn_pid" ] && kill -0 "$nspawn_pid" 2>/dev/null; then
    kill -TERM "$nspawn_pid" 2>/dev/null
    for _ in $(seq 1 30); do kill -0 "$nspawn_pid" 2>/dev/null || break; sleep 1; done
    kill -KILL "$nspawn_pid" 2>/dev/null
    wait "$nspawn_pid" 2>/dev/null
  fi
  for mount_point in "$root/dev" "$root/proc" "$root/sys" "$root/nix/store"; do
    [ -e "$mount_point" ] && umount -R -l "$mount_point" 2>/dev/null
  done
  # NixOS marks /var/empty immutable, and activation copies that flag into the
  # container root, so clear it before removing the private work directory.
  command -v chattr >/dev/null && find "$work" -exec chattr -i {} + 2>/dev/null
  rm -rf "$work" || printf 'container-installed: cleanup left %s\n' "$work" >&2
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# The node is evaluated from the given source tree, not from this script's
# checkout, so an archived or integrated tree can be checked unchanged.
cat > "$work/eval.nix" <<EOF
let
  flake = builtins.getFlake "path:$source";
  nixpkgs = flake.inputs.nixpkgs;
  pkgs = nixpkgs.legacyPackages.$target;
  nixos = import (nixpkgs + "/nixos");
  node = import (builtins.toPath "$source" + "/test/nixos/container-installed.nix") {
    inherit pkgs;
    yesiPackage = flake.packages.$target.default;
  };
in
(nixos { configuration = node; }).config.system.build.toplevel
EOF

printf 'container-installed: building %s node from %s\n' "$target" "$source"
started=$(date +%s)
if ! timeout "$build_timeout" nix build --impure --no-write-lock-file --no-link \
  --print-out-paths -L --expr "$(cat "$work/eval.nix")" > "$work/toplevel" 2> "$work/build.log"; then
  tail -n 40 "$work/build.log" >&2
  die "node build failed after $(( $(date +%s) - started ))s (see above)"
fi
toplevel=$(head -n 1 "$work/toplevel")
printf 'container-installed: node built in %ss: %s\n' "$(( $(date +%s) - started ))" "$toplevel"

mkdir -p "$root"/{nix/store,nix/var/nix/profiles,etc,var,run,proc,sys,dev,tmp,root}
touch "$root/etc/NIXOS"
ln -sfn "$toplevel" "$root/nix/var/nix/profiles/system"
# Activation runs in a private mount namespace so the host store bind never
# leaks and the container root keeps only generated /etc, /var and profile links.
unshare --mount --propagation private -- bash -c '
  set -euo pipefail
  mount --rbind /nix/store "$1/nix/store"
  mount -o remount,bind,ro "$1/nix/store"
  nixos-enter --root "$1" -c true
' _ "$root" || die "activation of the container root failed"

nspawn=(--quiet --register=no --machine="$machine" --directory="$root"
  --private-network --kill-signal=SIGRTMIN+3 --bind-ro=/nix/store)

printf 'container-installed: booting %s (timeout %ss)\n' "$machine" "$boot_timeout"
systemd-nspawn "${nspawn[@]}" -- /nix/var/nix/profiles/system/init > "$work/console.log" 2>&1 &
nspawn_pid=$!
deadline=$(( $(date +%s) + boot_timeout ))
while kill -0 "$nspawn_pid" 2>/dev/null && [ "$(date +%s)" -lt "$deadline" ]; do sleep 2; done

result=$root/var/lib/yesi-red/result.json
if kill -0 "$nspawn_pid" 2>/dev/null; then
  tail -n 60 "$work/console.log" >&2
  die "container did not shut down within ${boot_timeout}s"
fi
exit_status=0
wait "$nspawn_pid" || exit_status=$?
nspawn_pid=
if [ "$exit_status" != 0 ]; then
  tail -n 60 "$work/console.log" >&2
  die "container exited with status $exit_status before reporting"
fi
[ -f "$result" ] || { tail -n 60 "$work/console.log" >&2; die "guest probe wrote no result"; }

status=0
container_machine_id=$(cat "$root/etc/machine-id" 2>/dev/null || echo missing)
host_machine_id=$(cat /etc/machine-id 2>/dev/null || echo host)
[ "$container_machine_id" != "$host_machine_id" ] || status=1
after_host_state=$(host_state)
printf 'host_private_state: '
if [ "$after_host_state" = "$before_host_state" ]; then
  echo "PASS no host controller state, fixture or runtime change"
else
  echo "FAIL host state changed"; status=1
  printf 'before:\n%s\nafter:\n%s\n' "$before_host_state" "$after_host_state" >&2
fi
printf 'guest_state_in_container: '
if [ -s "$root/var/lib/yesi/control.db" ]; then
  echo "PASS controller state lives in the container root"
else
  echo "FAIL no controller state in the container root"; status=1
fi
printf 'guest_private_root: '
if [ "$container_machine_id" != "$host_machine_id" ]; then
  echo "PASS the container has its own /etc machine-id and writable /var"
else
  echo "FAIL the container shared the host /etc"
fi

"$toplevel/sw/bin/python3" - "$result" <<'PY' || status=1
import json, sys
result = json.load(open(sys.argv[1]))
for step in result["steps"]:
    print(("PASS " if step["ok"] else "FAIL ") + step["name"] + ": " + step["detail"])
print("guest probe: " + ("PASS" if result["ok"] else "FAIL"))
sys.exit(0 if result["ok"] else 1)
PY

if [ "$status" != 0 ]; then
  printf 'container-installed: FAIL\n' >&2
  tail -n 40 "$work/console.log" >&2
  exit 1
fi
printf 'container-installed: PASS\n'
