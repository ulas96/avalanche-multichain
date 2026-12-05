# One L1, one relayer, two apps on top: ICM messaging (icm/) and the ICTT bridge (ictt/).
# Each folder is its own Go module; this Makefile wires them together through
# l1/deploy/$(NETWORK)/chains.json, which `l1 services` writes and icm/ictt read.
NETWORK ?= local

-include .env
export

EWOQ := 0x56289e99c94b6912bfc12adc093c9b51124f0dc54ac7a766b2bc5ccf558d8027
APP_ENV := CHAINS=$(CURDIR)/l1/deploy/$(NETWORK)/chains.json STATE=$(CURDIR)/ictt/ictt-state.$(NETWORK).json
ifeq ($(NETWORK),local)
# Local test keys and values; never used anywhere else.
# ponytail: INITIAL_RESERVE_IMBALANCE = sum of l1/config/local.json alloc; change them together.
APP_ENV += PRIVATE_KEY=$(EWOQ) MINTER_ADMIN_KEY=$(EWOQ) MANAGER= TOKEN= HOME_RPC= REMOTE_RPC= HOME_REGISTRY= REMOTE_REGISTRY= \
	NATIVE_SYMBOL=TOK INITIAL_RESERVE_IMBALANCE=1001000
endif
L1 := cd l1 && ./bin/l1 -network $(NETWORK)

.PHONY: help bins test up down status icm-demo ictt-all e2e e2e-check e2e-fuji
help:
	@grep -E '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-10s %s\n", $$1, $$2}'

bins: ## build every binary: l1, avalanchego, Subnet-EVM, relayer, aggregator, icm, ictt
	$(MAKE) -C l1 bins
	cd icm && go build -o ../bin/icm .
	cd ictt && go build -o ../bin/ictt .

test: ## unit tests of all three modules
	cd l1 && go test ./...
	cd icm && go test ./...
	cd ictt && go test ./...

up: bins ## local: launch the L1, aggregator and relayer and leave them running
	@rm -f ictt/ictt-state.local.json   # a new network makes old ICTT addresses stale
	$(MAKE) -C l1 local-run

down: ## local: stop relayer, aggregator and network
	$(MAKE) -C l1 local-down

status: ## L1 state, validators and balances
	$(L1) status

icm-demo: ## ICM: deploy the messenger app on both chains, send a message each way (waits for delivery)
	$(APP_ENV) bin/icm deploy -chains $(CURDIR)/l1/deploy/$(NETWORK)/chains.json
	$(APP_ENV) bin/icm send -chains $(CURDIR)/l1/deploy/$(NETWORK)/chains.json -from cchain -to l1 "hello L1 $$(date +%s)"
	$(APP_ENV) bin/icm send -chains $(CURDIR)/l1/deploy/$(NETWORK)/chains.json -from l1 -to cchain "hello C-Chain $$(date +%s)"

ictt-all: ## ICTT: C-Chain ERC20 -> L1 native gas token, then send both ways
	@if [ "$(NETWORK)" = local ] || [ -z "$(TOKEN)" ]; then $(APP_ENV) bin/ictt deploy-test-token; fi
	$(APP_ENV) bin/ictt check
	$(APP_ENV) bin/ictt all

e2e: bins ## local tmpnet end-to-end test of every service (~3 min), tears everything down
	cd e2e && go test -tags e2e -count=1 -timeout 40m -v -run TestLocal .

e2e-check: bins ## every e2e check against the stack `make up` left running (leaves it running)
	cd e2e && go test -tags e2e -count=1 -timeout 20m -v -run TestRunning .

e2e-fuji: bins ## end-to-end test against your launched Fuji L1 + running relayer (skips if none)
	cd e2e && go test -tags e2e -count=1 -timeout 40m -v -run TestFuji .
