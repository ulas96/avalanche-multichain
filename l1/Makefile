# AvalancheGo and Subnet-EVM versions come from go.mod (tool directives), so the
# node, the plugin and the Go SDK this tool uses can never drift apart.
RELAYER_TAG    := icm-relayer-v1.8.4
AGGREGATOR_TAG := signature-aggregator-v0.6.1
SUBNET_EVM_ID  := srEXiWaHuhNyGwPUi444Tu47ZEDwxTWrbQiuD7FmgSAQ6X7Dy
NETWORK        ?= local

.PHONY: bins test local-run local-down clean
bins: bin/l1 bin/avalanchego bin/plugins/$(SUBNET_EVM_ID) bin/icm-relayer bin/signature-aggregator

bin/l1: $(shell find cmd internal -name '*.go' -o -name '*.hex' -o -name '*.txt') go.mod
	go build -o $@ ./cmd/l1

bin/avalanchego: go.mod
	go build -o $@ github.com/ava-labs/avalanchego/main

bin/plugins/$(SUBNET_EVM_ID): go.mod
	go build -o $@ github.com/ava-labs/avalanchego/graft/subnet-evm/plugin

# ponytail: releases ship Linux binaries only, so build from the tagged source (works on macOS too).
# GOEXPERIMENT=jsonv2 overrides a user-level nojsonv2 breaks their prometheus dependency.
bin/icm-relayer:
	rm -rf .build/relayer && git clone -q --depth 1 --branch $(RELAYER_TAG) https://github.com/ava-labs/icm-services .build/relayer
	cd .build/relayer/relayer && GOWORK=off GOTOOLCHAIN=go1.26.10 go build -ldflags "-X main.version=$(RELAYER_TAG)" -o $(CURDIR)/$@ ./main

bin/signature-aggregator:
	rm -rf .build/aggregator && git clone -q --depth 1 --branch $(AGGREGATOR_TAG) https://github.com/ava-labs/icm-services .build/aggregator
	cd .build/aggregator/signature-aggregator && GOWORK=off GOTOOLCHAIN=go1.26.10 go build -ldflags "-X main.version=$(AGGREGATOR_TAG)" -o $(CURDIR)/$@ ./main

test:
	go test ./...

# Same launch, but leaves the network, aggregator and relayer running (logs in deploy/local/).
# ponytail: plain background processes; a process supervisor is for real deployments, not this.
local-run: bins
	@test -f genesis/local.json || ./bin/l1 genesis
	./bin/l1 local-up
	./bin/l1 create
	./bin/l1 services
	nohup ./bin/signature-aggregator --config-file deploy/local/signature-aggregator.json > deploy/local/signature-aggregator.log 2>&1 &
	./bin/l1 -yes convert
	./bin/l1 init-vm
	nohup ./bin/icm-relayer --config-file deploy/local/relayer.json > deploy/local/icm-relayer.log 2>&1 &
	sleep 5 && ./bin/l1 msg
	./bin/l1 status
	@echo "relayer health: curl localhost:8085/health    stop: make local-down"

local-down:
	-pkill -f 'bin/icm-relayer --config-file deploy/local'
	-pkill -f 'bin/signature-aggregator --config-file deploy/local'
	./bin/l1 local-down

clean:
	rm -rf bin .build
