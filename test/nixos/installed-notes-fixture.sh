#!/usr/bin/env bash
# Provision the synthetic, disposable inputs for the installed acceptance check.
#
# Runs as root from yesi-fixture-setup.service before yesi.service and
# yesi-runtime.service start. It writes only fixture material: a private
# controller configuration, a fixture-only GitHub App key and webhook secret,
# a TLS certificate for the loopback API/archive fixture, the fixture SSH
# identities, three exact notes snapshots (A, B, failing C) with matching
# archives, and one preprovisioned ext4 volume. It never contacts a network,
# never uses a real credential, and refuses to reuse a non-empty fixture root.
set -euo pipefail
umask 077

root=
volume=
volume_id=
notes_source=
target_system=
acceptance_config=
authorized_keys=/etc/ssh/authorized_keys.d/yesi
service_user=yesi
operator=operator
operator_home=/home/operator
operator_group=
while (( $# )); do
  case $1 in
    --root) root=$2 ;;
    --volume) volume=$2 ;;
    --volume-id) volume_id=$2 ;;
    --notes-source) notes_source=$2 ;;
    --target-system) target_system=$2 ;;
    --acceptance-config) acceptance_config=$2 ;;
    --authorized-keys) authorized_keys=$2 ;;
    --service-user) service_user=$2 ;;
    --operator) operator=$2 ;;
    --operator-home) operator_home=$2 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
  shift 2
done
[[ $EUID == 0 ]]
[[ $root == /run/* && $volume == /var/lib/* ]]
[[ $volume_id =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]]
[[ $target_system == x86_64-linux || $target_system == aarch64-linux ]]
[[ -d $notes_source && -f $notes_source/flake.lock && -f $notes_source/variants/apply.sh ]]
[[ -f $acceptance_config && -f $authorized_keys ]]
id -u "$service_user" > /dev/null
id -u "$operator" > /dev/null
operator_group=$(id -gn "$operator")
[[ -n $operator_group ]]

if [[ -e $root && -n $(ls -A -- "$root") ]]; then
  echo "fixture root is not empty: $root" >&2
  exit 1
fi
install -d -m 0755 "$root"

# Fixture GitHub App credentials and the VM-only TLS identity. The provider
# keeps its fixed api.github.com/codeload.github.com URLs; the check maps both
# names to 127.0.0.1 and trusts only this certificate.
openssl genrsa -out "$root/github-key.pem" 2048 2>/dev/null
printf '%s\n' synthetic-webhook-secret-only-for-installed-vm > "$root/webhook-secret"
openssl rand -hex 24 | tr -d '\n' > "$root/notes-password"
openssl req -x509 -newkey rsa:2048 -noenc -days 7 -subj /CN=api.github.com \
  -addext subjectAltName=DNS:api.github.com,DNS:codeload.github.com \
  -keyout "$root/api-key.pem" -out "$root/api-cert.pem" 2>/dev/null
chmod 0644 "$root/api-cert.pem" "$root/webhook-secret"
chown "$service_user:$service_user" "$root/github-key.pem" "$root/webhook-secret"
chmod 0400 "$root/github-key.pem" "$root/webhook-secret"
chmod 0444 "$root/notes-password"

cat > "$root/config.json.pending" <<EOF
{
  "state_dir": "/var/lib/yesi",
  "github_app_id": 1,
  "repository": {"id": 2, "installation_id": 3, "name": "fixture/notes"},
  "github_private_key_file": "$root/github-key.pem",
  "webhook_secret_file": "$root/webhook-secret",
  "target_system": "$target_system",
  "hook_host": "hooks.example.test",
  "app_host": "notes.example.test",
  "hook_listen": "127.0.0.1:18080",
  "app_listen": "127.0.0.1:18081"
}
EOF
install -o "$service_user" -g "$service_user" -m 0400 "$root/config.json.pending" "$root/config.json"
rm -f "$root/config.json.pending"

# The operator is an unprivileged SSH client of the restricted yesi bridges.
# Both client identities are generated here and never leave this VM. The service
# module rendered one placeholder key per role; only the key material of each
# line is replaced, so the production `restrict,command=...` entries stay.
install -d -m 0700 -o "$operator" -g "$operator_group" "$operator_home/.ssh"
for role in admin observer; do
  ssh-keygen -q -t ed25519 -N '' -C "fixture-$role" -f "$root/client-$role"
  install -m 0400 -o "$operator" -g "$operator_group" "$root/client-$role" "$operator_home/.ssh/yesi-$role"
done
keys_pending=$(mktemp)
while IFS= read -r line; do
  role=
  case $line in
    *"/var/lib/yesi/admin.sock"*) role="admin" ;;
    *"/var/lib/yesi/observer.sock"*) role="observer" ;;
  esac
  if [[ -n $role && $line =~ ^(.*)(ssh-ed25519|ssh-rsa)[[:space:]] ]]; then
    printf '%s%s\n' "${BASH_REMATCH[1]}" "$(cat "$root/client-$role.pub")" >> "$keys_pending"
  else
    printf '%s\n' "$line" >> "$keys_pending"
  fi
done < "$authorized_keys"
install -m 0644 -o root -g root "$keys_pending" "$authorized_keys"
rm -f "$keys_pending"
cat > "$operator_home/.ssh/config" <<EOF
Host yesi-admin
  HostName 127.0.0.1
  User $service_user
  IdentityFile $operator_home/.ssh/yesi-admin
  IdentitiesOnly yes
  BatchMode yes
Host yesi-observer
  HostName 127.0.0.1
  User $service_user
  IdentityFile $operator_home/.ssh/yesi-observer
  IdentitiesOnly yes
  BatchMode yes
EOF
chown "$operator:$operator_group" "$operator_home/.ssh/config"
chmod 0600 "$operator_home/.ssh/config"

# Enrollment infers the repository from a GitHub remote, as for an operator.
install -d -m 0755 -o "$operator" -g "$operator_group" "$operator_home/fixture-repo"
runuser -u "$operator" -- git -C "$operator_home/fixture-repo" init --quiet --initial-branch=main
runuser -u "$operator" -- git -C "$operator_home/fixture-repo" remote add origin git@github.com:fixture/notes.git

# Three exact snapshots of the synthetic notes app. A starts without the
# seeded row so the fixture write is the only note. B adds 002.sql and its
# migration test; C adds the intentional failing test. The recipe keeps the
# locked inputs and linkage and only lowers the CGO optimisation per the
# recorded nested-KVM evidence.
snapshots=$root/snapshots
install -d -m 0700 "$snapshots"
cp -a "$notes_source/." "$snapshots/"
chmod -R u+w "$snapshots"
seed="INSERT OR IGNORE INTO notes(id, body) VALUES (1, 'synthetic alpha');"
grep -Fxq "$seed" "$snapshots/cmd/notes/migrations/001.sql"
grep -Fvx "$seed" "$snapshots/cmd/notes/migrations/001.sql" > "$snapshots/cmd/notes/migrations/001.sql.empty"
mv "$snapshots/cmd/notes/migrations/001.sql.empty" "$snapshots/cmd/notes/migrations/001.sql"
grep -Fq 'env.CGO_ENABLED = "1";' "$snapshots/flake.nix"
sed 's/env.CGO_ENABLED = "1";/env = { CGO_ENABLED = "1"; CGO_CFLAGS = "-O1 -g0"; };/' \
  "$snapshots/flake.nix" > "$snapshots/flake.nix.pending"
mv "$snapshots/flake.nix.pending" "$snapshots/flake.nix"

export GIT_AUTHOR_NAME='yesi installed fixture' GIT_AUTHOR_EMAIL=fixture@example.invalid
export GIT_COMMITTER_NAME='yesi installed fixture' GIT_COMMITTER_EMAIL=fixture@example.invalid
export GIT_AUTHOR_DATE=2026-01-01T00:00:00Z GIT_COMMITTER_DATE=2026-01-01T00:00:00Z
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
snapshot_git() {
  git -C "$snapshots" -c core.hooksPath=/dev/null -c commit.gpgsign=false "$@"
}
snapshot_git init --quiet --initial-branch=A
snapshot_git add -A
snapshot_git commit --quiet -m 'A: synthetic notes without a seeded row'
snapshot_a=$(snapshot_git rev-parse HEAD)
snapshot_git switch --quiet -c B "$snapshot_a"
bash "$snapshots/variants/apply.sh" B
snapshot_git add -A
snapshot_git commit --quiet -m 'B: migrate the existing note'
snapshot_b=$(snapshot_git rev-parse HEAD)
snapshot_git switch --quiet -c C "$snapshot_a"
bash "$snapshots/variants/apply.sh" failing-test
snapshot_git add -A
snapshot_git commit --quiet -m 'C: intentional fixture test failure'
snapshot_c=$(snapshot_git rev-parse HEAD)

install -d -m 0755 "$root/tarballs"
for sha in "$snapshot_a" "$snapshot_b" "$snapshot_c"; do
  snapshot_git archive --format=tar.gz --prefix=notes/ "$sha" > "$root/tarballs/$sha.tar.gz"
  chmod 0644 "$root/tarballs/$sha.tar.gz"
done
printf '{"a":"%s","b":"%s","c":"%s"}\n' "$snapshot_a" "$snapshot_b" "$snapshot_c" > "$root/commits.json"
chmod 0644 "$root/commits.json"
# The protected head starts at A; the check changes it before each delivery.
printf '%s\n' "$snapshot_a" > "$root/head"
chmod 0644 "$root/head"

# One preprovisioned volume with a fixed identity. Neither yesi nor the
# fixtures create, format or replace it on a recovery path.
install -d -m 0700 -o "$service_user" -g "$service_user" "$(dirname -- "$volume")"
[[ ! -e $volume ]]
truncate -s 96M "$volume"
mkfs.ext4 -q -F -U "$volume_id" "$volume"
chown "$service_user:$service_user" "$volume"
chmod 0600 "$volume"

install -m 0644 "$acceptance_config" "$root/acceptance-config.json"
printf '%s\n' 'disposable installed-acceptance fixture; synthetic only' > /etc/yesi-installed-fixture.disposable
printf 'A=%s B=%s C=%s\n' "$snapshot_a" "$snapshot_b" "$snapshot_c"
