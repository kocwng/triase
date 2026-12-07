#!/usr/bin/env bash
: <<'DOC'
The three scenarios in the README, each with every strategy RUNS times.
Needs data/cassette.jsonl (make eval-llm) but not the real model.

  normal   1.5 msg/s for 60 s, below what the model can handle
  flood    10 msg/s for 60 s, about 5x what the model can handle
  down     1.5 msg/s for 60 s, model returns 503 from t=15s to t=35s
DOC
set -euo pipefail
cd "$(dirname "$0")/.."
runs=${RUNS:-3}
speed=${SPEED:-0.1}
go build -o bin/ ./cmd/...
for s in ${SCENARIOS:-normal flood down}; do
  case $s in
    normal) ./bench/series.sh "$runs" 1.5 90  "$speed" 4 30s ""             normal ;;
    flood)  ./bench/series.sh "$runs" 10  600 "$speed" 4 30s ""             flood ;;
    down)   ./bench/series.sh "$runs" 1.5 90  "$speed" 4 30s "down:15s:20s" down ;;
  esac
done
