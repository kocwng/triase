Median of 3 runs per strategy, range in brackets. Folder: `results/series/normal`

| strategy | rejected | triaged by SLA | by LLM | first triage p50 | first triage p99 | category acc | urgent recall | urgent via LLM | needs_human recall | LLM calls/msg | wasted LLM work |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `direct` | 0.0% | 100.0% | 100.0% | 1.9 s | 2.8 s | 86.7% | 93.8% | 100.0% | 70.0% | 1.00 | 0.0% |
| `queue` | 0.0% | 100.0% | 100.0% | 1.9 s | 2.8 s | 86.7% | 93.8% | 100.0% | 70.0% | 1.00 | 0.0% |
| `degrade` | 0.0% | 100.0% | 100.0% | 1.9 s | 2.8 s | 86.7% | 93.8% | 100.0% | 70.0% | 1.00 | 0.0% |
| `twopass` | 0.0% | 100.0% | 100.0% | <1 ms | <1 ms | 86.7% | 93.8% | 100.0% | 70.0% | 1.00 | 0.0% |
