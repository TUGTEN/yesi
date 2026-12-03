#!/usr/bin/env bash
# Run only inside the disposable guest. stdout is the raw Nix export stream; the
# metadata file is the success-only payload for the separate guest status stream.
set -euo pipefail

if [[ $# != 3 || $1 != /* || $3 != /* ]]; then
  echo 'usage: guest-build SOURCE_DIR TARGET_SYSTEM METADATA_FILE' >&2
  exit 2
fi
case "$(uname -m):$2" in
  x86_64:x86_64-linux|aarch64:aarch64-linux) ;;
  *) echo 'target must match the native Linux guest architecture' >&2; exit 2 ;;
esac
source_dir=$1
target=$2
metadata=$3
# The image passes the manifest's export bound, so the guest never buffers more
# than the host accepts as one closure. The default is build.LinuxExportLimit.
max_export=${YESI_MAX_EXPORT_BYTES:-134217728}
[[ "$max_export" =~ ^[1-9][0-9]*$ ]] || { echo 'invalid export bound' >&2; exit 2; }
[[ -d "$source_dir" && -f "$source_dir/flake.lock" && ! -e "$metadata" ]] || exit 1
# No host configuration, registries, or substitutes should influence the recipe.
unset NIX_CONFIG
export NIX_CONFIG=$'experimental-features = nix-command flakes\nsandbox = true\nsubstituters =\naccept-flake-config = false\nconnect-timeout = 1'
HOME=$(mktemp -d)
export HOME
export_file=
cleanup() {
  rm -rf "$HOME"
  if [[ -n "$export_file" ]]; then rm -f -- "$export_file"; fi
}
trap cleanup EXIT
flake="path:$source_dir"
# The pinned image console markers are the launcher's only timing source; they
# carry no guest output or app data.
printf 'YESI_BUILDER check-start\n' >&2
nix --offline --log-format raw --print-build-logs flake check --no-update-lock-file --no-write-lock-file --no-registries "$flake" >&2
printf 'YESI_BUILDER check-done\n' >&2
root=$(nix --offline build --no-link --print-out-paths --no-update-lock-file --no-write-lock-file --no-registries "$flake#packages.$target.default")
[[ "$root" =~ ^/nix/store/[0-9abcdfghijklmnpqrsvwxyz]{32}-[A-Za-z0-9+._?=-]+$ ]] || exit 1
[[ -d "$root/bin" ]] || exit 1
mapfile -d '' entries < <(find "$root/bin" -mindepth 1 -maxdepth 1 -print0)
[[ ${#entries[@]} == 1 && -f "${entries[0]}" && -x "${entries[0]}" ]] || exit 1
name=${entries[0]##*/}
[[ "$name" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ ]] || exit 1
closure_text=$(nix-store --query --requisites "$root")
mapfile -t closure <<< "$closure_text"
[[ ${#closure[@]} -gt 0 && -n "$closure_text" ]] || exit 1
# Capture the complete export next to the status file before transmitting it, so
# the status can report the length and digest of exactly the bytes that are
# then sent. `head -c` stops one byte past the bound and pipefail makes an
# oversized or failed export fail the build instead of truncating silently.
export_file=$(mktemp "$(dirname -- "$metadata")/export.XXXXXXXX")
if ! nix-store --export "${closure[@]}" | head -c $((max_export + 1)) > "$export_file"; then
  echo 'cannot export the closure' >&2
  exit 1
fi
size=$(stat -c %s -- "$export_file")
[[ "$size" =~ ^[1-9][0-9]*$ && "$size" -le "$max_export" ]] || {
  echo 'closure export is empty or exceeds the image bound' >&2
  exit 1
}
digest=$(sha256sum -- "$export_file")
digest=${digest%% *}
[[ "$digest" =~ ^[0-9a-f]{64}$ ]] || exit 1
# Transmit exactly the counted and hashed bytes. Only after that stream ended is
# the status written: root, entrypoint, byte length, sha256 of the export.
cat -- "$export_file"
printf '%s\n%s\n%s\nsha256:%s\n' "$root" "bin/$name" "$size" "$digest" > "$metadata"
