#!/bin/sh
# Run from the repository root. Requires Go, curl and agent-browser with Chromium.
set -eu
umask 077
scratch=$(mktemp -d /tmp/yesi-proof.XXXXXXXX)
session="yesi-proof-$$"
pid=
cleanup() {
    if [ -n "$pid" ]; then
        kill -TERM "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    fi
    agent-browser --session "$session" close >/dev/null 2>&1 || true
    rm -rf "$scratch"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

out="$PWD/docs/review/dashboard"
mkdir -p "$out"
go build -mod=vendor -o "$scratch/yesi" ./cmd/yesi
browser() { agent-browser --session "$session" "$@"; }

capture() {
    name=$1 expected=$2
    shift 2
    : >"$scratch/address" # Clear the previous run before the child starts.
    "$scratch/yesi" dashboard "$@" >"$scratch/address" 2>"$scratch/cli-errors" &
    pid=$!
    url=
    for i in 1 2 3 4 5 6 7 8 9 10; do
        url=$(grep -Eo 'http://127\.0\.0\.1:[0-9]+/[^[:space:]]+' "$scratch/address" || true)
        [ -z "$url" ] || break
        sleep 0.2
    done
    if [ -z "$url" ]; then
        printf '%s: no private loopback URL printed\n' "$name" >&2
        exit 1
    fi
    if ! status=$(curl --noproxy '*' --max-time 8 -sS -o /dev/null -w '%{http_code}' "$url" 2>"$scratch/curl-errors"); then
        printf '%s: could not make the loopback HTTP request\n' "$name" >&2
        exit 1
    fi
    if [ "$status" != "$expected" ]; then
        printf '%s: expected HTTP %s, got %s\n' "$name" "$expected" "$status" >&2
        exit 1
    fi
    for viewport in desktop narrow; do
        case $viewport in desktop) width=1280 height=900;; narrow) width=390 height=844;; esac
        if ! browser set viewport "$width" "$height" >/dev/null 2>"$scratch/browser-errors" ||
           ! browser open "$url" >"$scratch/navigation" 2>&1 ||
           ! browser wait --load domcontentloaded >/dev/null 2>"$scratch/browser-errors"; then
            printf '%s/%s: Chromium could not load the dashboard\n' "$name" "$viewport" >&2
            exit 1
        fi
        fits=$(browser eval 'document.documentElement.scrollWidth <= innerWidth')
        if [ "$fits" != true ]; then
            printf '%s/%s: dashboard has horizontal overflow\n' "$name" "$viewport" >&2
            exit 1
        fi
        case $name in
            overview) check='const t = document.body.innerText; return document.querySelector("h1").textContent === "All apps" && document.querySelectorAll(".apps article").length === 3 && t.includes("FIXTURE DATA") && t.includes("Build failed") && t.includes("Not ready") && t.includes("Observer unavailable")';;
            healthy) check='return document.body.innerText.includes("FIXTURE DATA") && document.body.innerText.includes("Ready") && !document.body.innerText.includes("Failed commit")';;
            failed) check='const t = document.body.innerText; return t.includes("FIXTURE DATA") && t.includes("Ready") && t.includes("Fixture build failed") && /Desired commit\s+c{40}\b/.test(t) && /Serving commit\s+b{40}\b/.test(t) && /Failed commit\s+·\s+c{40}\b/.test(t)';;
            unavailable) check='const t = document.body.innerText; return t.includes("Observer unavailable") && !t.includes("Serving commit") && !t.includes("missing-observer.sock")';;
        esac
        if [ "$(browser eval "(() => { $check; })()" 2>/dev/null)" != true ]; then
            printf '%s/%s: dashboard content did not match the expected state\n' "$name" "$viewport" >&2
            exit 1
        fi
        browser screenshot --full "$out/$name-$viewport.png" >/dev/null
        chmod 644 "$out/$name-$viewport.png"
        printf '%s/%s: HTTP %s; %s×%s viewport; expected state shown; no horizontal overflow\n' "$name" "$viewport" "$status" "$width" "$height"
        if [ "$name" = overview ]; then
            if ! (
                browser click 'a[href="apps/site"]' &&
                browser wait --fn 'document.querySelector("h1")?.textContent === "site" && document.body.innerText.includes("Observed commit")' &&
                browser click 'nav a[href="../"]' &&
                browser wait --fn 'document.querySelector("h1")?.textContent === "All apps"'
            ) >"$scratch/browser-navigation" 2>&1; then
                printf '%s/%s: overview and detail navigation did not round-trip\n' "$name" "$viewport" >&2
                exit 1
            fi
            printf '%s/%s: selected site, then returned to all apps\n' "$name" "$viewport"
        fi
    done
    if ! kill -TERM "$pid" || ! wait "$pid"; then
        printf '%s: dashboard did not stop cleanly\n' "$name" >&2
        exit 1
    fi
    pid=
}

capture overview 200 --demo
capture healthy 200 notes --demo
capture failed 200 notes --demo --scenario failed
capture unavailable 503 notes --socket "$scratch/missing-observer.sock"
