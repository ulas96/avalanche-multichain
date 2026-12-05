# avalanche-l1

A Go CLI (`bin/l1`) that launches a permissioned Avalanche L1: Subnet-EVM, a proof-of-authority
validator manager, and an ICM relayer to the C-Chain. It runs the same steps locally (tmpnet) and on Fuji.

| Pinned | Version |
| --- | --- |
| AvalancheGo, Subnet-EVM, Go SDK | v1.15.3 (one source: `go.mod`) |
| ValidatorManager v2, PoAManager, TeleporterMessenger bindings | icm-contracts `main` (`internal/contracts/SOURCE.md`) |
| icm-relayer / signature-aggregator | v1.8.4 / v0.6.1 (`Makefile`) |

## Steps

Each command is idempotent and records what it produced in `state/<network>.json`.

| Command | What it does | Action list |
| --- | --- | --- |
| `l1 genesis` | Writes `genesis/<network>.json` from `config/<network>.json`: warp on, the validator manager proxy at `0xfacade…` with its ProxyAdmin at `0xdad0…`, and TeleporterMessenger pre-installed. Refuses to overwrite: the genesis is frozen once written. | Phase 2 |
| `l1 local-up` | Starts a 2-node tmpnet network (local only). | Phase 3 |
| `l1 create` | Sends `CreateSubnetTx` and `CreateChainTx`, has the nodes track the subnet, and waits for the chain to bootstrap. | Phase 4 |
| `l1 services` | Writes the signature-aggregator and relayer configs to `deploy/<network>/`, and deploys Teleporter on the C-Chain if it is missing. | Phase 4 relayer |
| `l1 -yes convert` | Sends `ConvertSubnetToL1Tx`. This is **irreversible**: without `-yes` it only prints the inputs. | Phase 4 |
| `l1 init-vm` | Deploys the ValidatorManager, upgrades and initializes the proxy, calls `initializeValidatorSet` with the P-Chain's signed conversion, then hands ownership to a `PoAManager` owned by `owner`. | Phase 4 |
| `l1 msg` | Sends a Teleporter message from the L1 to the C-Chain and one back, and waits until both are delivered. | Phase 4 relayer |
| `l1 status` | Prints the state file and each validator's weight and remaining P-Chain balance. | Phase 7 |

Keys come from `.env` in the repo root (git-ignored) or the environment, which takes precedence:

```sh
PRIVATE_KEY=0x...        # one account for every role on Fuji: P-Chain deployer, EVM deployer/owner, relayer
# Optional per-role overrides: PCHAIN_KEY, EVM_KEY, RELAYER_KEY (hex or PrivateKey-...),
# or RELAYER_KMS_KEY_ID + RELAYER_KMS_REGION for the relayer.
```

`PRIVATE_KEY` is ignored on `local`, which always uses the well-known EWOQ and Hardhat test keys. **Never**
use those keys anywhere else. `./bin/l1 -network fuji account` prints the P-Chain and EVM addresses to fund.

## Local rehearsal (Phase 3)

```sh
make bins          # l1, avalanchego, Subnet-EVM plugin, icm-relayer, signature-aggregator
make test          # the genesis must pass Subnet-EVM's own parse + Verify
make local-run     # the same launch, but leaves the L1, aggregator and relayer running
curl localhost:8085/health   # relayer health, while local-run is up (logs: deploy/local/*.log)
make local-down    # stop the relayer, the aggregator and the network
```

By hand:

```sh
./bin/l1 genesis && ./bin/l1 local-up && ./bin/l1 create && ./bin/l1 services
./bin/signature-aggregator --config-file deploy/local/signature-aggregator.json &
./bin/l1 -yes convert && ./bin/l1 init-vm
./bin/icm-relayer --config-file deploy/local/relayer.json &
./bin/l1 msg && ./bin/l1 status
./bin/l1 local-down
```

## Fuji (Phase 4)

1. Put `PRIVATE_KEY` in `.env` and run `./bin/l1 -network fuji account`. Its EVM address is the `owner` and the
   `relayerAddress`, and needs an `alloc` entry.
2. Fill in `config/fuji.json`: `evmChainId` (check [chainlist.org](https://chainlist.org) that it is unused), `alloc`
   (treasury and relayer), `owner` (the validator manager and ProxyAdmin owner; a Safe later), and `relayerAddress`.
   `l1 genesis` refuses the template's zero values.
3. Start 5 or more validators across regions with `deploy/fuji-node/docker-compose.yml`. Only port 9651 is public. Tunnel
   each node's API (`ssh -L 1965x:127.0.0.1:9650 vm`) and list the tunnels in `validatorUris`. Set `l1NodeUri` to a
   separate RPC node if you have one; otherwise the first validator serves the L1's RPC.
4. Fund the P-Chain address on the P-Chain from the Builder Console faucet. It needs `validatorBalanceNAVAX` per
   validator plus fees.
5. Run `./bin/l1 -network fuji genesis`, then `create`. When asked, restart every node with `SUBNET_ID=<subnetId>`.
6. Run `services`, start the aggregator (`docker run -v $PWD/deploy/fuji:/cfg avaplatform/signature-aggregator:v0.6.1 --config-file /cfg/signature-aggregator.json`),
   then run `-yes convert` and `init-vm`.
7. Start the relayer (`avaplatform/icm-relayer:v1.8.4` with `deploy/fuji/relayer.json`; it signs with `PRIVATE_KEY` unless `RELAYER_KEY`/KMS is set), fund
   `relayerAddress` with AVAX on the C-Chain, then run `msg`.

Commit `genesis/fuji.json` and `state/fuji.json`: together they are the chain's record.

## Hand-off to icm and ictt

`l1 services` also writes `deploy/<network>/chains.json` (`cchain` and `l1`: RPC URL, CB58 blockchain ID, and the
TeleporterRegistry / TestMessenger that `icm deploy` fills in). `../icm` and `../ictt` read it, so nobody copies
IDs or URLs by hand. The genesis enables the **native minter** precompile with `owner` as admin, which ICTT's
`NativeTokenRemote` needs; an L1 frozen without it needs a `precompileUpgrades` network upgrade instead. The relayer
configured here relays every Teleporter message between the two chains, so it serves ICM and ICTT too. The
end-to-end test of the whole stack lives in `../e2e` (`make e2e` at the repo root).

## Things this flow had to handle

- **Granite epochs:** a Warp message is checked against the signing validator set at the P-Chain height of the
  *receiving* chain's current epoch. Until that epoch moves past the conversion, nothing the L1 signs verifies there.
  `init-vm` and `msg` produce blocks until it has. An idle local C-Chain needs this; Fuji's C-Chain is already past it.
- **The aggregator caches validator sets for 60s.** Right after `convert` it can still report "no validators", so
  `init-vm` retries for up to 3 minutes.
- The Teleporter keyless deploy is not replay-protected. `local-up` therefore starts the local C-Chain with
  `allow-unprotected-txs`.
- The icm-services binaries are built with Go 1.26.10, the version their `go.mod` pins. Under Go 1.27 a dependency
  needs json v2, but their avalanchego v1.15.0 dependency panics at start under json v2.

## Not built yet

Ledger signing, the Safe multisig handoff, add/remove/reweight validator commands (templates:
avalanchego `wallet/subnet/primary/examples/{register-l1-validator,set-l1-validator-weight}`), Blockscout, and monitoring. These are action list Phases 5 and 6.
