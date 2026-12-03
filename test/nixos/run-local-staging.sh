#!/usr/bin/env bash
# Run on the Apple Silicon Mac; all app build/activation work is inside VMs.
set -euo pipefail
cd -- "$(git -C "$(dirname -- "$0")" rev-parse --show-toplevel)"

test_name=TestLocalStagingNotes
service_limit=34min
test_limit=33m
archived_source=0
case "$#:${1:-}" in
  0:) ;;
  1:--upgrade-recovery)
    test_name=TestLocalStagingUpgradeRecovery
    service_limit=96min
    test_limit=95m
    archived_source=1
    ;;
  1:--prepare-checkpoint)
    test_name=TestLocalStagingCheckpointPrepare
    service_limit=48min
    test_limit=47m
    archived_source=1
    ;;
  1:--replay-checkpoint)
    test_name=TestLocalStagingBReplay
    service_limit=26min
    test_limit=25m
    ;;
  *) echo 'usage: test/nixos/run-local-staging.sh [--upgrade-recovery|--prepare-checkpoint|--replay-checkpoint]' >&2; exit 2 ;;
esac
notes_commit=6d7605c2b2c1f6bdcb72817d3284f70152d16241
if [[ "$test_name" == TestLocalStagingBReplay ]]; then notes_commit=; fi
state="$HOME/.local/state/yesi-local"
instance=yesi-local
umask 077
mkdir -p "$state/lima"
export LIMA_HOME="$state/lima" COPYFILE_DISABLE=1
if ! mkdir "$state/run.lock"; then
  printf '%s\n' "A local staging run is already using $state/run.lock." >&2
  exit 1
fi
fixture=
checkout=
unit=
snapshots=
trap 'exit 130' INT
trap 'exit 143' TERM
cleanup() {
  if [[ -n "$unit" ]]; then vm sudo systemctl stop "$unit" >/dev/null 2>&1 || true; fi
  if [[ "$fixture" == /run/yesi-local-fixture.* ]]; then vm sudo rm -rf -- "$fixture" || true; fi
  if [[ "$checkout" == /tmp/yesi-checkout.* ]]; then vm rm -rf -- "$checkout" || true; fi
  if [[ -n "$snapshots" ]]; then rm -rf -- "$snapshots"; fi
  rmdir "$state/run.lock"
}
trap cleanup EXIT

if [[ -f "$LIMA_HOME/$instance/lima.yaml" ]]; then
  limactl start --yes --timeout=8m "$instance"
else
  limactl start --yes --timeout=8m --name="$instance" --mount-none test/nixos/local-controller.yaml
fi
vm() { limactl shell --workdir /tmp "$instance" "$@"; }

# Explicit source transfer, with neither .git nor an ambient home mount.
checkout=$(vm mktemp -d /tmp/yesi-checkout.XXXXXXXX)
fixture=$(vm sudo mktemp -d /run/yesi-local-fixture.XXXXXXXX)
[[ "$checkout" == /tmp/yesi-checkout.* && "$fixture" == /run/yesi-local-fixture.* ]]
unit="yesi-local-staging-${fixture##*.}.service"
vm sudo chmod 0755 "$fixture"
git archive HEAD | vm sh -ec 'tar -xf - -C "$1"' sh "$checkout"
# Include the local test implementation even while it is under review.
tar --format ustar -cf - flake.nix nix/builder/guest-build.sh nix/builder/profile.nix \
  internal/linuxhost/host.go internal/linuxhost/driver.go internal/linuxhost/intent_store.go internal/linuxhost/recovery.go \
  test/nixos/local-building-vm.nix test/nixos/local-runtime-vm.nix test/nixos/local-runtime.sh \
  test/nixos/local_staging_linux_test.go test/nixos/local_runtime_linux_test.go \
  test/nixos/local_recovery_linux_test.go test/nixos/local_controller_linux_test.go \
  test/nixos/local_replay_linux_test.go test/nixos/local_replay_checkpoint_test.go |
  vm sh -ec 'tar -xf - -C "$1"' sh "$checkout"
# The application comes from exact archived revisions, never a .git transfer.
source_a="$fixture/source"
notes_b= notes_c=
if [[ "$archived_source" == 1 ]]; then
  snapshots=$(mktemp -d "$state/upgrade-source.XXXXXXXX")
  git archive "$notes_commit:examples/notes" | tar -xf - -C "$snapshots"
  cp examples/notes/cmd/notes/{main.go,main_test.go} "$snapshots/cmd/notes/"
  # Only this fixture starts empty: the first HTTP write must get id 1 for B.
  migration="$snapshots/cmd/notes/migrations/001.sql"
  seed="INSERT OR IGNORE INTO notes(id, body) VALUES (1, 'synthetic alpha');"
  grep -Fxq "$seed" "$migration"
  grep -Fvx "$seed" "$migration" > "$migration.empty"
  mv "$migration.empty" "$migration"
  # Keep the synthetic SQLite build bounded under nested KVM. Do not change
  # the locked inputs, test command, CGO linkage, or the quick-check recipe.
  recipe="$snapshots/flake.nix"
  grep -Fq 'env.CGO_ENABLED = "1";' "$recipe"
  sed 's/env.CGO_ENABLED = "1";/env = { CGO_ENABLED = "1"; CGO_CFLAGS = "-O1 -g0"; };/' \
    "$recipe" > "$recipe.fixture"
  mv "$recipe.fixture" "$recipe"
  snapshot_git() {
    GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 \
      GIT_AUTHOR_DATE=2026-01-01T00:00:00Z GIT_COMMITTER_DATE=2026-01-01T00:00:00Z \
      git -C "$snapshots" -c core.hooksPath=/dev/null -c commit.gpgsign=false \
        -c user.name='yesi local fixture' -c user.email=fixture@example.invalid "$@"
  }
  snapshot_git init --quiet --initial-branch=A
  snapshot_git add -A
  snapshot_git commit --quiet -m 'A: fixture-only note write'
  notes_commit=$(snapshot_git rev-parse HEAD)
  snapshot_git switch --quiet -c B "$notes_commit"
  sh "$snapshots/variants/apply.sh" B
  snapshot_git add -A
  snapshot_git commit --quiet -m 'B: migrate existing notes'
  notes_b=$(snapshot_git rev-parse HEAD)
  snapshot_git switch --quiet -c C "$notes_commit"
  sh "$snapshots/variants/apply.sh" failing-test
  snapshot_git add -A
  snapshot_git commit --quiet -m 'C: intentional fixture test failure'
  notes_c=$(snapshot_git rev-parse HEAD)
  for sha in "$notes_commit" "$notes_b" "$notes_c"; do
    vm sudo install -d -m 0755 "$fixture/$sha"
    snapshot_git archive "$sha" | vm sudo tar --no-same-owner -xf - -C "$fixture/$sha"
  done
  source_a="$fixture/$notes_commit"
elif [[ "$test_name" == TestLocalStagingBReplay ]]; then
  # Replay reads its fixture commits from the checkpoint, not from this tree.
  source_a=
else
  vm sudo install -d -m 0755 "$source_a"
  git archive "$notes_commit:examples/notes" | vm sudo tar --no-same-owner -xf - -C "$source_a"
fi
printf 'controller=%s fixture A=%s B=%s C=%s\n' "$(git rev-parse HEAD)" "$notes_commit" "${notes_b:--}" "${notes_c:--}"

vm sh -ec '
  cd "$3"
  nix --extra-experimental-features "nix-command flakes" build --no-write-lock-file \
    --out-link "$HOME/yesi-builder-vm" -L path:.#local-staging-builder
  nix --extra-experimental-features "nix-command flakes" build --no-write-lock-file \
    --out-link "$HOME/yesi-runtime-vm" -L path:.#local-staging-runtime
  nix --extra-experimental-features "nix-command flakes" build --no-write-lock-file \
    --out-link "$HOME/yesi-volume-tools" -L path:.#local-staging-volume-tools
  nix --extra-experimental-features "nix-command flakes" develop --no-write-lock-file path:. \
    --command go test -mod=vendor -c -o "$HOME/yesi-notes-test" ./test/nixos
  sudo install -m 0555 "$HOME/yesi-notes-test" "$4/notes-test"
  if ! getent passwd yesi >/dev/null; then
    sudo useradd --system --user-group --groups kvm --home-dir /var/lib/yesi \
      --shell /run/current-system/sw/bin/nologin yesi
  fi
  builder=$(readlink -f "$HOME/yesi-builder-vm/bin/run-yesi-local-builder-vm")
  runtime=$(readlink -f "$HOME/yesi-runtime-vm/bin/run-yesi-local-runtime-vm")
  mkfs=$(readlink -f "$HOME/yesi-volume-tools-bin/bin/mkfs.ext4")
  printf "builder=%s\nruntime=%s\nmkfs=%s\n" "$builder" "$runtime" "$mkfs"
  exec sudo systemd-run --wait --pipe --collect --unit="$5" \
    -p User=yesi -p Group=yesi -p StateDirectory=yesi -p StateDirectoryMode=0700 \
    -p UMask=0077 -p NoNewPrivileges=true -p PrivateTmp=true -p ProtectSystem=strict \
    -p ProtectHome=true -p DevicePolicy=closed -p "DeviceAllow=/dev/kvm rw" -p RuntimeMaxSec="$9" \
    --setenv=YESI_LOCAL_STAGING=1 --setenv="YESI_BUILDER_VM=$builder" \
    --setenv="YESI_RUNTIME_VM=$runtime" --setenv="YESI_MKFS=$mkfs" --setenv="YESI_VM_CONSOLE=$2" \
    --setenv="YESI_NOTES_COMMIT=$1" --setenv="YESI_NOTES_SOURCE=$6" \
    --setenv="YESI_NOTES_B=$7" --setenv="YESI_NOTES_C=$8" \
    --setenv=YESI_REPLAY_CHECKPOINT=/var/lib/yesi/replay-checkpoint \
    "$4/notes-test" -test.v -test.run="^${10}$" -test.timeout="${11}"
' sh "$notes_commit" "${YESI_VM_CONSOLE:-0}" "$checkout" "$fixture" "$unit" "$source_a" \
  "$notes_b" "$notes_c" "$service_limit" "$test_name" "$test_limit"
