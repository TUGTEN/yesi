#!/usr/bin/env bash
# Installed acceptance on a native ARM64 Mac: one disposable, mount-free NixOS
# Lima controller runs the real yesi module with the packaged binaries and the
# installed lane's own fixtures. One documented command:
#
#   bash test/nixos/run-installed-local.sh --quick
#   bash test/nixos/run-installed-local.sh --full
#
# --quick proves the first installed A deployment; --full runs the installed
# A -> B -> failed C -> service restart -> runtime replacement parity pass.
# --source <commit> runs an immutable local snapshot commit instead of HEAD.
# --dry-run prints the plan and the snapshot fingerprint; it starts nothing.
#
# The controller is created from the snapshot's copy of
# test/nixos/lima-installed-controller.yaml in its own LIMA_HOME and is stopped
# and deleted on exit, including failures. The persistent yesi-local
# controller, live hosts, locks and commits are never used or touched.
set -euo pipefail
cd -- "$(git -C "$(dirname -- "$0")" rev-parse --show-toplevel)"

usage() {
  printf '%s\n' \
    'usage: test/nixos/run-installed-local.sh [--quick|--full] [--source <commit>] [--dry-run]' \
    '' \
    '  --quick             installed A only (default)' \
    '  --full              installed A, B, failed C, service restart, runtime replacement' \
    '  --source <commit>   run an immutable reviewed snapshot commit instead of HEAD' \
    '  --dry-run           print the plan and the snapshot fingerprint; start nothing'
}

mode=quick
dry_run=0
source=
while (( $# )); do
  case $1 in
    --quick) mode=quick ;;
    --full) mode=full ;;
    --source)
      (( $# >= 2 )) || { usage >&2; exit 2; }
      source=$2
      shift
      ;;
    --source=*) source=${1#*=} ;;
    --dry-run) dry_run=1 ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
  shift
done

case $mode in
  # Ceilings for one run, not latency targets. The first run also substitutes
  # the locked flake nixpkgs closure and the installed builder/runtime packages.
  quick) runtime_sec=5400; poll_sec=5700 ;;
  full) runtime_sec=12600; poll_sec=13200 ;;
esac
start_limit=10m

state="$HOME/.local/state/yesi-installed-local"
instance=yesi-installed-local
controller=test/nixos/lima-installed-controller.yaml
entry=test/nixos/lima-installed-entry.sh
runner_script=test/nixos/run-installed-local.sh
unit=yesi-installed-acceptance
guest_log=/var/log/$unit.log
export LIMA_HOME="$state/lima" COPYFILE_DISABLE=1
umask 077
log=
workdir=

# Exactly these snapshot files have to exist in the reviewed commit; the guest
# receives the archive of that commit and nothing else.
snapshot_files=(
  "$controller"
  test/nixos/lima-installed-base.nix
  "$entry"
  test/nixos/installed-node.nix
  test/nixos/installed-acceptance.py
  test/nixos/installed-github-fixture.py
  test/nixos/installed-notes-fixture.sh
  test/nixos/installed-deliver.py
)

die() { printf 'run-installed-local: %s\n' "$*" >&2; exit 1; }

# Portable bounded execution: macOS lacks timeout(1).
bounded() {
  local limit=$1 pid watchdog rc=0
  shift
  "$@" &
  pid=$!
  ( sleep "$limit"; kill -TERM "$pid" 2>/dev/null && sleep 2; kill -KILL "$pid" 2>/dev/null ) </dev/null >/dev/null 2>&1 &
  watchdog=$!
  wait "$pid" || rc=$?
  kill "$watchdog" 2>/dev/null || true
  wait "$watchdog" 2>/dev/null || true
  return "$rc"
}

vm() { limactl shell --workdir /tmp "$instance" "$@"; }

resolve_source() {
  local path runner_blob snapshot_blob dirty
  if [[ -n $source ]]; then
    snapshot=$(git rev-parse --verify --quiet "$source^{commit}") ||
      die "$source is not a commit"
  else
    dirty=$(git status --porcelain --untracked-files=no)
    if [[ -n $dirty ]]; then
      printf '%s\n' 'Tracked files differ from HEAD:' >&2
      printf '%s\n' "$dirty" >&2
      die 'commit or review them, or pass --source <reviewed snapshot commit>'
    fi
    snapshot=$(git rev-parse --verify 'HEAD^{commit}')
  fi
  for path in "${snapshot_files[@]}"; do
    git cat-file -e "$snapshot:$path" 2>/dev/null ||
      die "snapshot $snapshot lacks $path"
  done
  runner_blob=$(git hash-object -- "$runner_script")
  snapshot_blob=$(git rev-parse "$snapshot:$runner_script")
  [[ $runner_blob == "$snapshot_blob" ]] ||
    die "this runner (blob $runner_blob) is not the snapshot's copy (blob $snapshot_blob); run the snapshot's own script"
}

fingerprint() {
  local path
  printf 'host=%s limactl=%s\n' "$(uname -m)" "$(limactl --version 2>&1 | head -1)"
  printf 'snapshot=%s tree=%s\n' "$snapshot" "$(git rev-parse "$snapshot^{tree}")"
  for path in "${snapshot_files[@]}"; do
    printf 'snapshot-file=%s blob=%s\n' "$path" "$(git rev-parse "$snapshot:$path")"
  done
}

plan() {
  printf '%s\n' \
    "mode=$mode acceptance_limit=${runtime_sec}s poll_limit=${poll_sec}s start_limit=$start_limit" \
    "instance=$instance lima_home=$LIMA_HOME state=$state" \
    "controller=$controller unit=$unit guest_log=$guest_log"
  resolve_source
  fingerprint
  printf '%s\n' \
    "limactl start --yes --timeout=$start_limit --name=$instance --mount-none <snapshot>/$controller" \
    "guest preflight: aarch64, /dev/kvm present, nix-build, Lima admin user" \
    'guest checkout: mktemp -d /tmp/yesi-installed.XXXXXXXX' \
    "transfer: git archive $snapshot | limactl shell tar -x" \
    "build and activate: systemd-run --unit=$unit -p RuntimeMaxSec=$runtime_sec --setenv=YESI_INSTALLED_ADMIN_USER=<guest admin> bash $entry <checkout> $mode" \
    'entry: nix-build locked-flake nixosSystem (lima-installed-base.nix + installed-node.nix), then <system>/bin/switch-to-configuration test' \
    'poll unit state every 10s and stream the guest log while waiting' \
    'post-check: limactl shell sudo true (admin SSH/sudo preserved)' \
    "cleanup: limactl stop --force $instance; limactl delete --force $instance"
}

cleanup() {
  local rc=$?
  if [[ -n $log ]]; then
    printf 'installed acceptance finished with status %s; log %s\n' "$rc" "$log" >&2
  fi
  if [[ -f "$workdir/created" && -d "$LIMA_HOME/$instance" ]]; then
    printf 'removing disposable %s\n' "$instance" >&2
    bounded 180 limactl stop --force "$instance" >/dev/null 2>&1 || true
    bounded 120 limactl delete --force "$instance" >/dev/null 2>&1 || true
  fi
  if [[ -n $workdir ]]; then
    rm -rf -- "$workdir"
  fi
  rmdir "$state/run.lock" 2>/dev/null || true
}

log_offset=0

sync_guest_log() {
  local size
  size=$(vm sudo stat -c %s "$guest_log" 2>/dev/null) || return 0
  size=${size:-0}
  if (( size > log_offset )); then
    vm sudo tail -c +$((log_offset + 1)) "$guest_log" | sed 's/^/  guest | /'
    log_offset=$size
  fi
}

preflight_guest() {
  vm sh -ec '
    set -eu
    uname -m
    nixos-version
    nix --version
    test -c /dev/kvm
    printf "kvm=present\n"
    command -v nix-build >/dev/null
    printf "nix-build=present\n"
    printf "cpus=%s\n" "$(nproc)"
    printf "admin=%s\n" "$(id -un)"
  '
}

send_checkout() {
  local checkout=$1
  git archive --format=tar "$snapshot" | vm sh -ec 'tar -xf - -C "$1"' sh "$checkout"
}

launch_acceptance() {
  local admin=$1 checkout=$2
  vm sudo rm -f -- "$guest_log"
  vm sudo systemd-run --remain-after-exit --unit="$unit" \
    --property=RuntimeMaxSec="$runtime_sec" \
    --property=StandardOutput=append:"$guest_log" \
    --property=StandardError=append:"$guest_log" \
    --setenv=YESI_INSTALLED_ADMIN_USER="$admin" \
    /run/current-system/sw/bin/bash "$checkout/$entry" "$checkout" "$mode"
}

poll_acceptance() {
  local deadline=$(( $(date +%s) + poll_sec )) active sub result code unreachable=0
  local out
  while :; do
    out=$(bounded 25 vm sudo systemctl show -p ActiveState -p SubState -p Result -p ExecMainStatus "$unit" 2>/dev/null) || out=
    if [[ -z $out ]]; then
      unreachable=$((unreachable + 1))
      if (( unreachable >= 12 )); then
        printf '%s\n' 'guest control path unreachable for about two minutes' >&2
        return 1
      fi
    else
      unreachable=0
      active= sub= result= code=
      while IFS='=' read -r key value; do
        case $key in ActiveState) active=$value;; SubState) sub=$value;; Result) result=$value;; ExecMainStatus) code=$value;; esac
      done <<<"$out"
      printf 'unit %s: %s/%s result=%s status=%s\n' "$unit" "${active:-?}" "${sub:-?}" "${result:-?}" "${code:-?}"
      case $active/$sub in
        inactive/*|failed/*|active/exited)
          [[ $result == success && $code == 0 ]] && vm sudo grep -Fxq "YESI_INSTALLED_RESULT=pass mode=$mode" "$guest_log"
          return
          ;;
      esac
    fi
    sync_guest_log
    if (( $(date +%s) >= deadline )); then
      printf 'installed acceptance exceeded %ss\n' "$poll_sec" >&2
      return 1
    fi
    sleep 10
  done
}

main() {
  local head admin checkout status=0 phase activated=0
  head=$snapshot
  printf 'installed acceptance: mode=%s snapshot=%s acceptance_limit=%ss poll_limit=%ss\n' \
    "$mode" "$snapshot" "$runtime_sec" "$poll_sec"
  fingerprint
  git cat-file -p "$snapshot:$controller" >"$workdir/controller.yaml"
  [[ ! -e "$LIMA_HOME/$instance" ]] || die "refusing to remove an existing $instance; inspect it first"
  touch "$workdir/created"
  bounded 660 limactl start --yes --timeout="$start_limit" --name="$instance" \
    --mount-none "$workdir/controller.yaml"
  preflight=$(preflight_guest) ||
    die 'guest preflight failed: aarch64, /dev/kvm, nix-build and a Lima admin user are required'
  printf '%s\n' "$preflight"
  admin=$(sed -n 's/^admin=//p' <<<"$preflight")
  [[ -n $admin ]] || die 'guest did not report a Lima admin user'
  checkout=$(vm mktemp -d /tmp/yesi-installed.XXXXXXXX)
  [[ $checkout == /tmp/yesi-installed.* ]] || die "unexpected guest checkout $checkout"
  printf 'guest checkout=%s admin=%s\n' "$checkout" "$admin"
  send_checkout "$checkout"
  launch_acceptance "$admin" "$checkout"
  poll_acceptance || status=$?
  sync_guest_log
  printf '%s\n' '--- guest log ---'
  vm sudo cat "$guest_log" 2>/dev/null || printf '%s\n' '(guest log unavailable)' >&2
  printf '%s\n' '--- end guest log ---'
  phase=$(vm sudo sed -n 's/^== phase \(.*\) at .*$/\1/p' "$guest_log" 2>/dev/null | tail -1) || phase=
  if vm sudo grep -Fq 'admin path kept:' "$guest_log" 2>/dev/null; then activated=1; fi
  if (( status != 0 )); then
    printf '%s\n' '--- first guest errors ---'
    vm sudo grep -m 5 -E '^error: ' "$guest_log" 2>/dev/null || true
    printf '%s\n' '--- failed guest units ---'
    vm sudo systemctl --failed --no-pager 2>/dev/null | head -20 || true
  fi
  if bounded 120 vm sudo /run/current-system/sw/bin/true; then
    if (( activated )); then
      printf '%s\n' 'admin SSH and sudo preserved after activation'
    else
      printf '%s\n' 'admin SSH and sudo still work (activation not reached)'
    fi
  else
    printf '%s\n' 'admin SSH or sudo unreachable from the host' >&2
    status=1
  fi
  if (( status == 0 )); then
    printf 'installed acceptance passed (mode=%s snapshot=%s last_phase=%s)\n' "$mode" "$head" "${phase:-?}"
  else
    printf 'installed acceptance failed (mode=%s snapshot=%s last_phase=%s)\n' "$mode" "$head" "${phase:-?}" >&2
  fi
  return "$status"
}

command -v limactl >/dev/null || die 'limactl is required'
case $(uname -m) in arm64|aarch64) ;; *) die 'the installed controller requires native ARM64' ;; esac

if (( dry_run )); then
  plan
  exit 0
fi

resolve_source
mkdir -p "$state/lima" "$state/logs"
log="$state/logs/$(date -u +%Y%m%dT%H%M%SZ)-$mode.log"
workdir=$(mktemp -d "${TMPDIR:-/tmp}/yesi-installed-local.XXXXXXXX")
if ! mkdir "$state/run.lock" 2>/dev/null; then
  rm -rf -- "$workdir"
  die "another installed acceptance run holds $state/run.lock"
fi
trap 'exit 130' INT
trap 'exit 143' TERM
trap cleanup EXIT

main 2>&1 | tee "$log"
exit "${PIPESTATUS[0]}"
