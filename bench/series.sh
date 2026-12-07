#!/usr/bin/env bash
: <<'DOC'
Runs every strategy <runs> times, interleaved (direct, queue, degrade,
twopass, direct, ...) so slow drift on the laptop hits all of them
equally. Then prints the median table.

  bench/series.sh <runs> <rate> <n> <speed> <slots> <sla> <chaos> <label>
DOC
set -euo pipefail
cd "$(dirname "$0")/.."

runs=$1 rate=$2 n=$3 speed=$4 slots=$5 sla=$6 chaos=${7:-} label=${8:-baseline}
dir=results/series/$label
mkdir -p "$dir"
for i in $(seq 1 "$runs"); do
  for s in direct queue degrade twopass; do
    echo "== run $i/$runs $s"
    OUT=$dir ./bench/run.sh "$s" "$rate" "$n" "$speed" "$slots" "$sla" "$chaos" "$s-$i" | tail -1
  done
done
go run ./bench/summarize "$dir" | tee "$dir/summary.md"
