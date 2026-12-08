.PHONY: build test model eval-rules eval-llm bench series chaos replay

STRATEGY ?= twopass
RATE     ?= 10
N        ?= 600
SPEED    ?= 0.1
SLOTS    ?= 4
SLA      ?= 30s
RUNS     ?= 3

build:             ## Build all binaries into bin/
	go build -o bin/ ./cmd/...

test:              ## Unit tests + offline regression test against the cassette
	go vet ./... && go test -race ./...

model:             ## Gemma 3 4B with llama-server on :8081, 4 slots (downloads ~2.5 GB the first time)
	llama-server -hf ggml-org/gemma-3-4b-it-GGUF:Q4_K_M --port 8081 -np 4 -c 8192 --jinja -ngl 99 --no-webui --no-mmproj

eval-rules:        ## Score the rules engine on the dev set
	go run ./cmd/eval -provider rules -data data/dev.jsonl -label rules-dev

eval-llm:          ## Score Gemma on dev+test and record the cassette (needs `make model`)
	go run ./cmd/eval -provider llm -c 4 -data data/dev.jsonl,data/test.jsonl -record data/cassette.jsonl -label gemma

bench: build       ## One run: make bench STRATEGY=twopass
	./bench/run.sh $(STRATEGY) $(RATE) $(N) $(SPEED) $(SLOTS) $(SLA) "$(CHAOS)" $(STRATEGY)

series: build      ## All four strategies, RUNS times each, interleaved
	./bench/series.sh $(RUNS) $(RATE) $(N) $(SPEED) $(SLOTS) $(SLA) "$(CHAOS)" $(LABEL)

replay:            ## Regenerate docs/data.js for the replay page from data/ and results-published/
	go run ./bench/export-replay
