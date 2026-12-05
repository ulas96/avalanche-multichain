# avalanche-ictt

Make an ERC20 on the C-Chain the native gas token of your Avalanche L1, with Avalanche Interchain Token Transfer (ICTT).

```
C-Chain (home)                                   your L1 (remote)
ERC20 --lock--> ERC20TokenHome ==ICM/relayer==> NativeTokenRemote --mint--> native coin
ERC20 <-unlock- ERC20TokenHome <=ICM/relayer== NativeTokenRemote <--burn--- native coin
```

The contracts are Ava Labs' audited ICTT contracts, deployed from Go through the bindings in
[`github.com/ava-labs/icm-services`](https://github.com/ava-labs/icm-services), which include ABI and bytecode.
You don't need Solidity or Foundry. Each command is one step of the ICTT End-to-End Action List and
ends with that step's checks; deployed addresses are saved to `ictt-state.json`, so commands can be rerun.

## Run

```bash
cp .env.example .env    # fill it in
set -a; source .env; set +a

go run . check              # Step 1: ICM, registries, blockchain IDs, minter rights, gas (read-only)
go run . setup-l1-icm       # only if check says Teleporter/registry is missing on the L1
go run . deploy-test-token  # only if you have no TOKEN yet (Fuji test ERC20, 1e10 minted to you)
go run . deploy-home        # Step 2: ERC20TokenHome on the C-Chain
go run . deploy-remote      # Step 3: NativeTokenRemote on the L1 + native-minter setEnabled
go run . register           # Step 4: waits until the home sees the registration
go run . collateral         # Step 5: locks INITIAL_RESERVE_IMBALANCE worth of TOKEN in the home
go run . send               # Step 6: AMOUNT C-Chain -> L1, arrives as native gas coin
go run . send-back          # Step 6: AMOUNT native coin L1 -> C-Chain
go run . report-fees        # Step 8: run on a schedule; releases collateral for burned L1 gas
```

`go run . all` runs Steps 2–6 in order once `check` passes and the relayer is up.

## What your L1 must allow

- **Native minter precompile** (`0x0200…0001`) enabled, with `MINTER_ADMIN_KEY` as admin or manager. If the
  precompile isn't enabled at all, the L1 operator has to activate it through a network upgrade
  (`upgrade.json` → `precompileUpgrades`); this tool can't do that.
- **Only the NativeTokenRemote mints.** Any other minter role can mint unbacked coin, so remove those roles
  or put them under governance once the bridge works.
- **`INITIAL_RESERVE_IMBALANCE` = the L1's native supply that exists today** (genesis allocation etc.).
  The home requires the same value in `TOKEN` as collateral before the first transfer.
- **Teleporter v1.0.0**, because that's what Fuji runs. `setup-l1-icm` sends the keyless pre-signed deploy
  transaction. If the node refuses it as unprotected, add the printed tx hash to
  `allow-unprotected-tx-hashes` in the L1's chain config and restart the node, or put the messenger in genesis.

## Relayer

Nothing crosses chains until a relayer delivers it, registration included. Use the one `l1 services` configures
(`../l1/deploy/<network>/relayer.json`, health on `:8085/health`); it relays every Teleporter message between the
L1 and the C-Chain. Its address needs gas on both chains. Relayer fees are zero, so your own relayer is the one delivering.

## With the l1 tool

Set `CHAINS=../l1/deploy/<network>/chains.json` and `HOME_RPC`, `REMOTE_RPC`, `HOME_REGISTRY` and `REMOTE_REGISTRY`
come from it (run `icm deploy` first: it puts a TeleporterRegistry on both chains). Set `STATE=ictt-state.<network>.json`
to keep each network's deployments apart. The root `Makefile` (`make ictt-all`) does both.

## Mainnet

Set `HOME_RPC=https://api.avax.network/ext/bc/C/rpc`, `HOME_REGISTRY=0x7C43605E14F391720e1b37E49C78C4b03A488d98`,
and `MANAGER` to a multisig. Rehearse on Fuji first.

## Not included

Upgradeable proxies, relayer fees, multi-hop and `sendAndCall` (Step 7 of the action list). None of these is needed
for a basic bridge; add them on top of the same bindings when you need them.

`go test ./...` checks amount scaling.
