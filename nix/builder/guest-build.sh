#!/usr/bin/env bash
# Run only inside the disposable guest. stdout is the raw Nix export stream.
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
[[ -d "$source_dir" && -f "$source_dir/flake.lock" && ! -e "$metadata" ]] || exit 1
# No host configuration, registries, or substitutes should influence the recipe.
unset NIX_CONFIG
export NIX_CONFIG=$'experimental-features = nix-command flakes\nsandbox = true\nsubstituters =\naccept-flake-config = false\nconnect-timeout = 1'
HOME=$(mktemp -d)
export HOME
trap 'rm -rf "$HOME"' EXIT
flake="path:$source_dir"
nix --offline --log-format raw --print-build-logs flake check --no-update-lock-file --no-write-lock-file --no-registries "$flake" >&2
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
nix-store --export "${closure[@]}"
printf '%s\n%s\n' "$root" "bin/$name" > "$metadata"
