# Scoped to the disposable fixture. Called only over its private guest agent.
set -euo pipefail
umask 077
volume=/var/lib/yesi-notes
handoff=/run/yesi-local-handoff
receipt=$volume/receipt.json
candidate=$volume/candidate.json
trace=$volume/fixture-trace
binding=/run/yesi-notes.binding
unit=fixture-notes.service
origin=http://127.0.0.1:18080

[[ $# == 2 && $2 =~ ^[a-f0-9-]{36}$ ]]
op=$1
volume_id=$2
if ! mountpoint -q "$volume"; then
  mkdir -p "$volume"
  mount -o nodev,nosuid -U "$volume_id" "$volume"
fi
[[ $(findmnt -n --mountpoint "$volume" -o UUID) == "$volume_id" ]]
boot_id=$(cat /proc/sys/kernel/random/boot_id)
current=$receipt
if [[ -e "$candidate" ]]; then current=$candidate; fi

progress() {
  if [[ "$op" == resume ]] && grep -Fqw yesi.fixture-console /proc/cmdline; then
    printf 'YESI_RESUME_PROGRESS %s\n' "$1" > /dev/console
  fi
}
main_pid() { systemctl show --property=MainPID --value "$unit"; }

ready() {
  local commit headers pid entry
  [[ -f "$current" && -f /run/yesi-notes.env && -f "$binding" ]] || return 1
  [[ $(jq -ceS 'del(.phase)' "$current") == "$(< "$binding")" ]] || return 1
  commit=$(jq -er .commit "$current") || return 1
  systemctl is-active --quiet "$unit" || return 1
  pid=$(main_pid) || return 1
  IFS= read -r entry < /run/yesi-notes.env || return 1
  [[ "$entry" == NOTES_ENTRY=/nix/store/* && $(readlink -- "/proc/$pid/exe") == "${entry#NOTES_ENTRY=}" ]] || return 1
  headers=$(curl -fsS --max-time 2 --dump-header - --output /dev/null "$origin/readyz") || return 1
  grep -Fixq "X-Yesi-Commit: $commit" <<< "${headers//$'\r'/}"
}

persist() {
  local pending
  pending=$(mktemp "$volume/.receipt.XXXXXXXX")
  cat > "$pending"
  sync -f "$pending"
  mv -T "$pending" "$1"
  sync -f "$volume"
}

stop_app() {
  local pid
  pid=$(main_pid)
  systemctl stop "$unit"
  [[ $(main_pid) == 0 && ( "$pid" == 0 || ! -e "/proc/$pid" ) ]]
  if [[ "$pid" != 0 ]]; then printf 'stop %s %s\n' "$boot_id" "$pid" >> "$trace"; fi
}

load_job() {
  mkdir -p "$handoff"
  if ! mountpoint -q "$handoff"; then mount -t 9p -o trans=virtio,ro,nodev,nosuid yesihandoff "$handoff"; fi
  job=$handoff/job.json
  root=$(jq -er .root "$job")
  entry=$(jq -er .entrypoint "$job")
  commit=$(jq -er .receipt.commit "$job")
  digest=$(jq -er .receipt.digest "$job")
  generation=$(jq -er .receipt.generation "$job")
  [[ "$root" =~ ^/nix/store/[0-9abcdfghijklmnpqrsvwxyz]{32}-[A-Za-z0-9+._?=-]+$ ]]
  [[ "$entry" =~ ^bin/[A-Za-z0-9][A-Za-z0-9._+-]*$ && "$commit" =~ ^[a-f0-9]{40}$ && "$digest" =~ ^sha256:[a-f0-9]{64}$ && "$generation" =~ ^[1-9][0-9]*$ ]]
  jq -e '.receipt.app == "notes" and .receipt.env == "staging"' "$job" > /dev/null
}

verify_export() {
  local actual imported requisites export_file
  local -a paths
  export_file=$(mktemp /var/tmp/yesi-import.XXXXXXXX)
  # Inline the filename so it remains available when the shell exits.
  trap 'rm -f -- '"$export_file" EXIT
  progress copy-export
  head -c $((128 * 1024 * 1024 + 1)) "$handoff/export" > "$export_file"
  [[ $(stat -c %s "$export_file") -le $((128 * 1024 * 1024)) ]]
  actual=$(sha256sum < "$export_file")
  [[ "sha256:${actual%% *}" == "$digest" ]]
  progress import-export
  imported=$(nix-store --import < "$export_file")
  grep -Fxq "$root" <<< "$imported"
  requisites=$(nix-store --query --requisites "$root")
  progress verify-closure
  mapfile -t paths <<< "$requisites"
  nix-store --verify-path "${paths[@]}"
  [[ -f "$root/$entry" && ! -L "$root/$entry" && -x "$root/$entry" ]]
}

start_app() {
  local write=0 pid
  if jq -e '.fixture_write == true' "$job" > /dev/null; then write=1; fi
  printf 'NOTES_ENTRY=%s\nLISTEN_ADDR=127.0.0.1:18080\nDATA_DIR=%s/data\nYESI_COMMIT=%s\nYESI_FIXTURE_PASSWORD=local-test-only\nYESI_FIXTURE_WRITE=%s\n' \
    "$root/$entry" "$volume" "$commit" "$write" > /run/yesi-notes.env
  jq -ceS '.receipt | del(.phase)' "$job" > "$binding"
  progress start-writer
  systemctl start "$unit"
  pid=$(main_pid)
  [[ "$pid" =~ ^[1-9][0-9]*$ ]]
  printf '%s %s %s %s\n' "$op" "$boot_id" "$pid" "$(jq -er .receipt.operation_id "$job")" >> "$trace"
  sync -f "$volume"
  progress writer-started
  local deadline=$((SECONDS + 45))
  until ready; do
    if (( SECONDS >= deadline )); then
      journalctl -u "$unit" -n 15 --no-pager >&2 || true
      return 1
    fi
    sleep .2
  done
  progress writer-ready
}

case "$op" in
  inspect)
    exact=null
    if [[ -e "$current" ]]; then exact=$(jq -ec . "$current"); fi
    live=false
    if ready; then live=true; fi
    jq -cn --arg boot_id "$boot_id" --arg volume_id "$volume_id" \
       --argjson receipt "$exact" --argjson ready "$live" --argjson pid "$(main_pid)" '$ARGS.named'
    ;;
  prepare)
    [[ ! -e "$candidate" ]]
    load_job
    [[ $(jq -er .receipt.phase "$job") == candidate ]]
    if [[ "$generation" == 1 ]]; then
      [[ ! -e "$receipt" && $(main_pid) == 0 && ! -e "$volume/data" ]]
    else
      [[ $(jq -er .phase "$receipt") == active ]]
      [[ $(jq -ceS . "$receipt") == "$(jq -ceS .previous "$job")" ]]
      [[ "$generation" == "$(( $(jq -er .generation "$receipt") + 1 ))" ]]
      ready
    fi
    verify_export
    if [[ "$generation" == 1 ]]; then
      install -d -m 0700 -o notes -g notes "$volume/data"
      chmod 0755 "$volume"
    else
      stop_app
    fi
    jq -ec .receipt "$job" | persist "$candidate"
    current=$candidate
    start_app
    ;;
  confirm)
    [[ "$current" == "$candidate" && $(jq -er .phase "$candidate") == candidate ]]
    ready
    jq -ec '.phase = "active"' "$candidate" | persist "$receipt"
    rm -- "$candidate"
    sync -f "$volume"
    ;;
  abort)
    [[ "$current" == "$candidate" && $(jq -er .phase "$candidate") == candidate ]]
    stop_app
    jq -ec '.phase = "aborted"' "$candidate" | persist "$candidate"
    ;;
  stop)
    [[ "$current" == "$receipt" && $(jq -er .phase "$receipt") == active ]]
    stop_app
    sync -f "$volume"
    umount "$volume"
    ;;
  resume)
    progress verify-job
    load_job
    [[ "$current" == "$receipt" && $(main_pid) == 0 && -f "$volume/data/notes.db" ]]
    [[ $(jq -er .phase "$receipt") == active ]]
    [[ $(jq -ceS . "$receipt") == "$(jq -ceS .receipt "$job")" ]]
    verify_export
    start_app
    ;;
  version|notes|write-note)
    [[ $(jq -er .phase "$current") == active ]]
    ready
    case "$op" in
      version) curl -fsS --max-time 2 "$origin/version" ;;
      notes) curl -fsS --max-time 2 -u fixture:local-test-only "$origin/notes" ;;
      write-note) [[ $(curl -fsS --max-time 2 --output /dev/null --write-out '%{http_code}' -u fixture:local-test-only -X POST "$origin/notes") == 201 ]] ;;
    esac
    ;;
  migration-count)
    sqlite3 -readonly "$volume/data/notes.db" "SELECT count(*) FROM schema_migrations WHERE name = '002.sql';"
    ;;
  trace) cat -- "$trace" ;;
  conflict-receipt)
    # Negative-test setup, on an isolated copy with no app process.
    [[ "$current" == "$receipt" && $(main_pid) == 0 && $(jq -er .phase "$receipt") == active ]]
    jq -ec '.operation_id = "conflicting-fixture-operation"' "$receipt" | persist "$receipt"
    ;;
  *) exit 2 ;;
esac
