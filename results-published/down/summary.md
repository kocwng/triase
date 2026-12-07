Median of 3 runs per strategy, range in brackets. Folder: `results/series/down`

| strategy | rejected | triaged by SLA | by LLM | first triage p50 | first triage p99 | category acc | urgent recall | urgent via LLM | needs_human recall | LLM calls/msg | wasted LLM work |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `direct` | 0.0% | 66.7% | 66.7% | 1.9 s | 2.5 s | 57.8% | 56.2% | 56.2% | 50.0% | 1.67 | 0.0% |
| `queue` | 0.0% | 66.7% (66.7%–67.8%) | 66.7% (66.7%–67.8%) | 1.9 s | 2.5 s (2.5 s–2.9 s) | 57.8% (57.8%–58.9%) | 56.2% | 56.2% | 50.0% | 1.67 | 0.0% |
| `degrade` | 0.0% | 100.0% | 58.9% | 1.6 s | 2.5 s | 84.4% | 93.8% | 43.8% | 65.0% | 0.73 | 0.0% |
| `twopass` | 0.0% | 100.0% | 90.0% (88.9%–90.0%) | <1 ms | <1 ms | 85.6% | 93.8% | 75.0% (68.8%–75.0%) | 70.0% | 1.04 (1.03–1.04) | 0.0% |
