#!/usr/bin/env bash
# Validation spikes on a real Apple Silicon Mac (RFC 0001 §17).
# Prerequisites: `make build`, `tupac init`, `tupac guest install`, `tupac up`.
#
#   scripts/spikes/run-all.sh [linux-image]
#
# Each spike prints PASS/FAIL/SKIP plus measurements, to check a host or to attach to a
# bug report.
set -uo pipefail

TUPAC=${TUPAC:-tupac}
IMG=${1:-alpine:3.20}
MACOS_IMG=${MACOS_IMG:-}
results=()
pass() { results+=("PASS $1 $2"); echo "PASS $1 $2"; }
fail() { results+=("FAIL $1 $2"); echo "FAIL $1 $2"; }
skip() { results+=("SKIP $1 $2"); echo "SKIP $1 $2"; }
ms() { python3 -c 'import time; print(int(time.time()*1000))'; }

echo "== host"; sw_vers; sysctl -n machdep.cpu.brand_string hw.memsize; $TUPAC version

# S3: Linux cold boot latency (create = clone + boot + agent ready + configure)
echo "== S3 linux boot latency"
$TUPAC image pull "$IMG" >/dev/null || { fail S3 "cannot pull $IMG"; }
times=()
for i in 1 2 3 4 5; do
  t0=$(ms)
  id=$($TUPAC sandbox create --image "$IMG" --network isolated --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])') || { fail S3 "create failed"; break; }
  t1=$(ms)
  times+=($((t1 - t0)))
  out=$($TUPAC sandbox exec "$id" -- uname -r)
  $TUPAC sandbox rm "$id" >/dev/null
done
if ((${#times[@]})); then
  sorted=($(printf '%s\n' "${times[@]}" | sort -n))
  p50=${sorted[$(( ${#sorted[@]} / 2 ))]}
  pass S3 "create->running ms: ${times[*]} (p50 ${p50} ms; first includes ext4 rootfs build); guest kernel $out"
fi

# S4 (partial): only DHCP and DNS are checked here; netstack throughput has a Go benchmark
# (go test ./internal/netstack -bench Throughput).
echo "== NAT networking"
id=$($TUPAC sandbox create --image "$IMG" --network bridge --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
if $TUPAC sandbox exec "$id" --shell -- 'wget -q -O /dev/null https://example.com && echo ok' | grep -q ok; then
  pass NET "guest reaches the internet over VZ NAT"
else
  fail NET "no internet from guest (check console: tupac sandbox logs $id)"
fi

# S1 (CLI form): restarting the daemon must not touch running VMs; they are re-adopted.
echo "== S1/adoption"
$TUPAC down >/dev/null && $TUPAC up >/dev/null
if [[ $($TUPAC sandbox get "$id" | python3 -c 'import json,sys; print(json.load(sys.stdin)["state"])') == running ]] &&
   $TUPAC sandbox exec "$id" -- true; then
  pass ADOPT "VM kept running across a daemon restart and was re-adopted"
else
  fail ADOPT "VM not adopted after daemon restart"
fi

# S2: save/restore (sleep/wake) with NAT + vsock devices
echo "== S2 sleep/wake"
# A background process only survives sleep/wake if guest *memory* was restored.
pid=$($TUPAC sandbox exec "$id" --shell -- 'setsid sleep 100000 >/dev/null 2>&1 < /dev/null & echo $!')
t0=$(ms)
if $TUPAC sandbox sleep "$id" >/dev/null; then
  t1=$(ms)
  $TUPAC sandbox start "$id" >/dev/null
  t2=$(ms)
  if $TUPAC sandbox exec "$id" -- kill -0 "$pid"; then
    pass S2 "save $((t1 - t0))ms, restore $((t2 - t1))ms, process $pid survived (memory restored)"
  else
    fail S2 "process $pid gone after wake: memory state was not restored"
  fi
else
  fail S2 "sleep failed (see tupac sandbox logs --vmm $id)"
fi
$TUPAC sandbox rm "$id" >/dev/null

# S7: third macOS VM refused (needs a sealed macOS image)
echo "== S7 macOS 2-slot limit"
if [[ -n $MACOS_IMG ]]; then
  a=$($TUPAC sandbox create --image "$MACOS_IMG" --network isolated --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
  b=$($TUPAC sandbox create --image "$MACOS_IMG" --network isolated --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
  if out=$($TUPAC sandbox create --image "$MACOS_IMG" --network isolated 2>&1); then
    fail S7 "third macOS VM was admitted!"
  elif grep -q "macos-slots-exhausted" <<<"$out"; then
    pass S7 "third macOS VM refused with HTTP 429 macos-slots-exhausted"
  else
    fail S7 "unexpected error: $out"
  fi
  $TUPAC sandbox rm "$a" "$b" >/dev/null
else
  skip S7 "set MACOS_IMG to a sealed macOS image (tupac image seal)"
fi

echo; echo "== summary"; printf '%s\n' "${results[@]}"
