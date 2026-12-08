#!/usr/bin/env bash
: <<'DOC'
One load-test run against one strategy. Starts fakellm and triase on
fresh ports, floods triase with loadgen, then stops both.

  bench/run.sh <strategy> <rate> <n> <speed> <slots> <sla> <chaos> <label>
DOC
set -euo pipefail
cd "$(dirname "$0")/.."

strategy=$1 rate=$2 n=$3 speed=$4 slots=$5 sla=$6 chaos=${7:-} label=${8:-$1}
out=${OUT:-results/load}
logs=$(mktemp -d)
# loadgen needs /admin/*, which triase only serves when a token is set
export ADMIN_TOKEN=${ADMIN_TOKEN:-bench-local}

./bin/fakellm -addr 127.0.0.1:8091 -slots "$slots" -speed "$speed" >"$logs/fakellm.log" 2>&1 &
fpid=$!
RATE_LIMIT=0 STRATEGY=$strategy ADDR=127.0.0.1:8090 LLM_URL=http://127.0.0.1:8091 WORKERS=$slots SLA=$sla \
  ./bin/triase >"$logs/triase.log" 2>&1 &
tpid=$!
trap 'kill $fpid $tpid 2>/dev/null; wait $fpid $tpid 2>/dev/null || true' EXIT

for _ in $(seq 1 50); do
  curl -sf 127.0.0.1:8090/healthz >/dev/null && curl -sf 127.0.0.1:8091/health >/dev/null && break
  sleep 0.1
done

args=(-rate "$rate" -n "$n" -label "$label" -out "$out")
[ -n "$chaos" ] && args+=(-chaos "$chaos")
./bin/loadgen "${args[@]}"
