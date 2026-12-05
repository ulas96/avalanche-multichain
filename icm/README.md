# avalanche-icm

Send messages both ways between the **Fuji C-Chain** and a **permissioned (PoA) Subnet-EVM L1** using Avalanche ICM (Teleporter), from Go.

```
C-Chain app ──sendCrossChainMessage──▶ TeleporterMessenger ──Warp msg──┐
                                                                       │ icm-relayer collects BLS sigs
L1 app ◀──receiveTeleporterMessage── TeleporterMessenger ◀─────────────┘
```

- `main.go`: a CLI that deploys the app contracts, sends messages and reads them. It uses the Go bindings from `github.com/ava-labs/icm-services`, so you don't need Solidity tools.
- The chains come from a `chains.json` (`-chains FILE`): RPC URL, CB58 blockchain ID and deployed contract addresses. `../l1` writes it to `l1/deploy/<network>/chains.json` when you run `l1 services`.

## Quick start (from the repo root)

```sh
make up          # local L1 + aggregator + relayer (or launch on Fuji with ../l1)
make icm-demo    # deploy the app on both chains, send a message each way; each send waits for delivery
```

By hand: `bin/icm <deploy|send|read> -chains l1/deploy/local/chains.json ...` with `PRIVATE_KEY` set.

## Prerequisites

- Your L1 runs Subnet-EVM with Warp turned on, and TeleporterMessenger at `0x253b2784c75e510dD0fF1da844684a1aC0aa5fcf`.
  `../l1` puts it in the genesis and deploys it on the C-Chain (`l1 services`).
- Its validator nodes are reachable on their staking port (9651 by default). The relayer contacts them over P2P to collect signatures for L1 → C-Chain messages.
- One funded key for deploying and sending (`PRIVATE_KEY`), with AVAX on the C-Chain and gas tokens on the L1.

## 1. Deploy the messaging app on both chains

```sh
PRIVATE_KEY=0x... go run . deploy -chains ../l1/deploy/local/chains.json
```

This deploys a `TeleporterRegistry` and a `TestMessenger` app on each chain and writes their addresses into `chains.json`. To reuse a registry that already exists, put its address in `registry` before you run the command.

## 2. Run the relayer

Use the relayer `l1 services` configures (`../l1/deploy/<network>/relayer.json`, health on `:8085/health`). It relays
every Teleporter message between the L1 and the C-Chain, this app's included.

## 3. Send and read

```sh
PRIVATE_KEY=0x... go run . send -chains ../l1/deploy/local/chains.json -from cchain -to l1 "hello from C-Chain"
go run . read -chains ../l1/deploy/local/chains.json -on l1 -from cchain

PRIVATE_KEY=0x... go run . send -chains ../l1/deploy/local/chains.json -from l1 -to cchain "hello from L1"
go run . read -chains ../l1/deploy/local/chains.json -on cchain -from l1
```

`send` prints the tx hash and the Teleporter `messageID`, then waits until the destination app holds the message (up to 2 minutes).

## Notes

- Fees are 0: your own relayer delivers the messages. Pass a fee token and amount to `SendMessage` if you want third-party relayers to deliver them.
- `TestMessenger` is ICM's reference app: it stores the last message received from each source chain. For your own logic, write a contract that implements `ITeleporterReceiver`, then generate a binding with `abigen` and use it in place of `testmessenger`.
- `go test ./...` checks that blockchain IDs parse into Teleporter's byte form.
