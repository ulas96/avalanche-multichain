# avalanche-multichain

Launch a permissioned Avalanche L1 and use it across chains, from Go, without the Builder Console:

```
            l1/  Subnet-EVM L1: PoA validator manager, Warp, TeleporterMessenger, native minter
                 + signature-aggregator + ONE icm-relayer (L1 <-> C-Chain, every Teleporter message)
                      │ writes l1/deploy/<network>/chains.json (RPCs, blockchain IDs, registries)
          ┌───────────┴───────────┐
   icm/  ICM messaging app     ictt/  ICTT bridge: C-Chain ERC20 -> L1 native gas token
         (TestMessenger,              (ERC20TokenHome -> NativeTokenRemote)
          both directions)
```

| Folder | What it is | Details |
| --- | --- | --- |
| `l1/` | L1 launcher: genesis, create, convert, validator manager, relayer and aggregator configs | [l1/README.md](l1/README.md) |
| `icm/` | Teleporter messaging app: deploy, send (waits for delivery), read | [icm/README.md](icm/README.md) |
| `ictt/` | ICTT End-to-End Action List, one command per step, each with its checks | [ictt/README.md](ictt/README.md) |
| `e2e/` | End-to-end test of every service above | below |

Each folder is its own Go module with its own pins. Requirements: Go 1.27, git, macOS or Linux.

## Local, in three commands

```sh
make bins       # l1, avalanchego, Subnet-EVM, icm-relayer, signature-aggregator, icm, ictt
make up         # 2-node local network, the L1, aggregator (:8082) and relayer (:8085), left running
make icm-demo   # message C-Chain -> L1 and back
make ictt-all   # test ERC20 on C-Chain becomes the L1's gas token; send there and back
make down
```

## End-to-end test

```sh
make e2e        # throwaway local network, ~3 min once built, tears everything down
```

One subtest per service, in order; the first failure stops the run and names the service:

| Subtest | Proves |
| --- | --- |
| `L1` | genesis, create, `ConvertSubnetToL1Tx`, validator manager initialized, validators reported by `l1 status` |
| `SignatureAggregator` | `:8082/health` is 200 (it already signed the conversion) |
| `Relayer` | `:8085/health` is 200, and a raw Teleporter message goes L1 → C-Chain and back |
| `ICM` | registry + TestMessenger on both chains; a message each way is delivered and readable |
| `ICTT` | `check`, home + remote deployed, remote registered, collateralized, tokens minted on the L1 as native coin, sent back as ERC20, burned fees reported |
| `RelayerRecovery` | a message sent while the relayer is down is delivered after it restarts |

Logs of the aggregator and relayer: `l1/deploy/local/*.log`.

## Fuji

1. Launch the L1 with `l1/` (its README, "Fuji"): `.env` with `PRIVATE_KEY`, `l1/config/fuji.json`, validators,
   `genesis`, `create`, `services`, aggregator, `-yes convert`, `init-vm`, relayer.
2. Fill the ICTT part of `.env` (see `.env.example`).
3. `make NETWORK=fuji icm-demo ictt-all`
4. `make e2e-fuji` re-checks the relayer, ICM and ICTT against it (skipped while `l1/state/fuji.json` has no
   initialized validator set). `RELAYER_URL` overrides `http://127.0.0.1:8085`.

## Notes

- The L1 genesis enables the native minter with `owner` as admin, because ICTT's `NativeTokenRemote` mints the L1's
  native coin. An L1 created elsewhere without it needs a `precompileUpgrades` network upgrade before ICTT works.
- `INITIAL_RESERVE_IMBALANCE` must equal the L1's native supply at genesis; locally that is 1,001,000
  (`l1/config/local.json` alloc), set in the Makefile and in `e2e/e2e_test.go`.
- No `go.work`: the modules don't import each other, and a workspace would raise l1's dependencies (and the node it
  builds) to the highest version any module asks for.
