# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

Go tooling that launches a permissioned Avalanche L1 (Subnet-EVM, PoA validator manager, Warp, Teleporter, native
minter) plus one signature-aggregator and one icm-relayer, then runs two apps across L1 <-> C-Chain: ICM messaging
(`icm/`) and an ICTT bridge that turns a C-Chain ERC20 into the L1's native gas token (`ictt/`). Same steps run
locally (tmpnet) and on Fuji (`NETWORK=fuji`).

## Commands (repo root)

```sh
make bins       # builds l1/bin/{l1,avalanchego,plugins/<SubnetEVM ID>,icm-relayer,signature-aggregator}, bin/{icm,ictt}
make test       # unit tests of l1, icm, ictt (each `cd <mod> && go test ./...`)
make up / down  # local network + L1 + aggregator (:8082) + relayer (:8085), left running / stopped
make icm-demo   # ICM message each way
make ictt-all   # ICTT deploy + send both ways
make e2e        # full local end-to-end (~3 min once built, needs `make bins`), tears down after
make e2e-check  # same checks against the stack `make up` left running; leaves it running
make e2e-fuji   # same checks against a launched Fuji L1 (skips if l1/state/fuji.json not initialized)
```

Single unit test: `cd l1 && go test ./internal/genesis -run TestBuildParsesWithSubnetEVM` (run from inside the module).
The e2e test is behind the `e2e` build tag (`cd e2e && go test -tags e2e -run TestLocal .`). Its subtests (`L1`,
`Chains`, `Relayer`, `SignatureAggregator`, `ICM`, `ICTT`, `Rerun`, `RelayerRecovery`) build on each other's state, so they can't be run
alone; the first failure stops the run. Relayer/aggregator logs: `l1/deploy/local/*.log`.

## Architecture

- **Four independent Go modules** (`l1`, `icm`, `ictt`, `e2e`), each with its own pins. There is deliberately **no
  `go.work`**: they don't import each other, and a workspace would raise l1's deps (and the node it builds). Run Go
  commands from inside the relevant module.
- **Hand-off file:** `l1 services` writes `l1/deploy/<network>/chains.json` (RPC URLs, CB58 blockchain IDs,
  registries). `icm deploy` adds TeleporterRegistry/TestMessenger addresses to it; `ictt` reads it via `CHAINS=` and
  keeps its own deployments in `ictt/ictt-state.<network>.json` via `STATE=`. The root `Makefile` wires these paths.
- **`l1/`** (`cmd/l1/main.go` is the whole CLI; `internal/{pchain,evm,genesis,config}`): idempotent steps
  `genesis → local-up → create → services → -yes convert → init-vm → msg/status`, each recording output in
  `l1/state/<network>.json`. Inputs are `l1/config/<network>.json`; the genesis (`l1/genesis/<network>.json`) is frozen
  once written (`genesis` refuses to overwrite). `convert` is irreversible and needs `-yes`. The `l1` binary uses
  relative paths, so run it from `l1/` (the Makefile does `cd l1 && ./bin/l1 -network $(NETWORK)`).
- **`icm/`** (`main.go`: `deploy|send|read`) and **`ictt/`** (`main.go` dispatch, `steps.go` one func per ICTT Action
  List step, `chain.go` RPC/tx helpers) deploy contracts through Go bindings from `github.com/ava-labs/icm-services`;
  no Solidity toolchain.
- **`e2e/e2e_test.go`** shells out to the built binaries (`l1/bin/*`, `bin/icm`, `bin/ictt`), not to Go packages, and
  probes the endpoints directly with stdlib HTTP/JSON-RPC (no deps in its go.mod). `TestRunning` = `make e2e-check`.

## Versions and generated code

- AvalancheGo / Subnet-EVM / Go SDK come from one place: `l1/go.mod` (tool directives), so node, plugin and SDK
  can't drift. Relayer/aggregator tags are in `l1/Makefile`; they are built from source with `GOTOOLCHAIN=go1.26.10`
  because their avalanchego dep panics under Go 1.27's json v2. Go 1.27 otherwise.
- `l1/internal/contracts/*` are bindings copied from icm-contracts (commit in `SOURCE.md`) with rewritten imports:
  don't edit by hand, re-copy to upgrade. `l1/internal/genesis/bytecode/*.hex` and `l1/internal/evm/teleporter/*.txt`
  are embedded artifacts.

## Gotchas

- Local always uses the well-known EWOQ/Hardhat test keys; `PRIVATE_KEY` from `.env` is only used on Fuji. The root
  Makefile `-include`s and exports `.env`; `.env` values can't have inline comments or quotes.
- `INITIAL_RESERVE_IMBALANCE` must equal the L1's genesis native supply: locally 1,001,000 = sum of
  `l1/config/local.json` alloc, hard-coded in both the root `Makefile` and `e2e/e2e_test.go`. Change all three together.
- `make up` deletes `ictt/ictt-state.local.json` (a new network makes old addresses stale); `TestLocal` also deletes
  `l1/genesis/local.json`.
- Granite epochs: Warp messages verify against the receiving chain's epoch validator set, so `init-vm`/`msg` produce
  blocks until the epoch passes the conversion; the aggregator caches validator sets 60s, so `init-vm` retries ~3 min.
- Code style: deliberate simplifications are marked with `// ponytail:` comments naming the limit and upgrade path.
