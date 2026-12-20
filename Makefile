SHELL := /bin/sh
ifeq ($(OS),Windows_NT)
GO ?= go
else
GO ?= go
endif

STUDIO := uv run --project studio
BUILD := build
BUNDLE_CONFIG ?= studio.avito.yaml
BOT_SRC := ./cmd/bot
MOCK_SRC := ./cmd/mockllm
ifeq ($(OS),Windows_NT)
BIN_EXT := .exe
else
BIN_EXT :=
endif
LABELS := examples/fixtures/judge_calibration.jsonl

.PHONY: help setup build demo test test-studio test-bot bench bench-data bench-harness \
        bundle run release docker clean fmt lint studio-check

help:
	@echo "Targets: setup build bundle demo test bench release docker run fmt clean"

setup:
	cd bot && go mod download
	uv sync --project studio

build:
	cd bot && go build -trimpath -ldflags "-s -w" -o ../$(BUILD)/chatbot$(BIN_EXT) $(BOT_SRC)
	cd bot && go build -trimpath -ldflags "-s -w" -o ../$(BUILD)/mockllm$(BIN_EXT) $(MOCK_SRC)

bundle:
	$(STUDIO) studio build --config $(BUNDLE_CONFIG) --out $(BUILD)/bundle.reab

test: test-studio test-fixture test-bot

test-studio:
	$(STUDIO) pytest studio/tests -q

test-fixture:
	$(STUDIO) python -m studio.testfixture --out $(BUILD)/fixtures/roundtrip.reab \
		--expect $(BUILD)/fixtures/roundtrip.json

test-bot:
	cd bot && go test ./... -count=1

demo: build
	$(STUDIO) python -m studio.demo

run: build
	$(BUILD)/chatbot$(BIN_EXT) -config $${BOT_CONFIG_PATH:-bot.yaml}

bench: build release bundle bench-data bench-harness
	$(STUDIO) python -m studio.benchreport

bench-data:
	$(STUDIO) studio bench-data --out $(BUILD)/bench/kb10k.reab --docs 10000

bench-harness:
	cd bot && go build -trimpath -ldflags "-s -w" -o ../$(BUILD)/bench/benchbot$(BIN_EXT) ./cmd/bench

release:
	cd bot && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o ../$(BUILD)/chatbot-linux-amd64 $(BOT_SRC)
	cd bot && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o ../$(BUILD)/chatbot-linux-arm64 $(BOT_SRC)
	cd bot && CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o ../$(BUILD)/chatbot-darwin-arm64 $(BOT_SRC)
	@ls -lh $(BUILD)/chatbot-* 2>/dev/null || true

docker:
	docker build -f bot/Dockerfile -t rea-chatbot:dev .

fmt:
	cd bot && gofmt -w .
	$(STUDIO) python -m compileall -q studio/src studio/qgen

lint:
	cd bot && go vet ./...
	$(STUDIO) python -m compileall -q studio/src studio/qgen

studio-check:
	$(STUDIO) studio --help

clean:
	rm -rf $(BUILD)
