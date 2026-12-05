// Command avalanche-icm sends and reads ICM (Teleporter) messages between chains listed in chains.json.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/icm-services/abi-bindings/go/teleporter/TeleporterMessenger"
	"github.com/ava-labs/icm-services/abi-bindings/go/teleporter/registry/TeleporterRegistry"
	"github.com/ava-labs/icm-services/abi-bindings/go/teleporter/tests/TestMessenger"
	"github.com/ava-labs/libevm/accounts/abi/bind"
	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/core/types"
	"github.com/ava-labs/libevm/crypto"
	"github.com/ava-labs/libevm/ethclient"
)

// TeleporterMessenger is deployed with Nick's method, so it has the same address on every chain.
var teleporterAddr = common.HexToAddress("0x253b2784c75e510dD0fF1da844684a1aC0aa5fcf")

type Chain struct {
	RPC          string `json:"rpc"`
	BlockchainID string `json:"blockchainID"` // CB58
	Registry     string `json:"registry"`     // TeleporterRegistry, filled by deploy
	Messenger    string `json:"messenger"`    // TestMessenger app, filled by deploy
}

func (c Chain) ID() ([32]byte, error) { return ids.FromString(c.BlockchainID) }

func loadChains(path string) (map[string]*Chain, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	chains := map[string]*Chain{}
	return chains, json.Unmarshal(b, &chains)
}

func saveChains(path string, chains map[string]*Chain) error {
	b, err := json.MarshalIndent(chains, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: icm deploy | send -from A -to B MSG | read -on B -from A   (all take -chains FILE)")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := run(ctx, os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	configFile := fs.String("chains", "chains.json", "chains file (l1 services writes l1/deploy/<network>/chains.json)")
	from := fs.String("from", "cchain", "source chain name")
	to := fs.String("to", "l1", "destination chain name (send)")
	on := fs.String("on", "l1", "chain to read from (read)")
	gas := fs.Int64("gas", 300_000, "gas limit for executing the message on the destination")
	fs.Parse(args)

	chains, err := loadChains(*configFile)
	if err != nil {
		return err
	}
	get := func(name string) (*Chain, error) {
		if c, ok := chains[name]; ok {
			return c, nil
		}
		return nil, fmt.Errorf("chain %q not in %s", name, *configFile)
	}

	switch cmd {
	case "deploy":
		for name, c := range chains {
			if c.Messenger != "" {
				fmt.Printf("%s: already deployed, messenger %s\n", name, c.Messenger)
				continue
			}
			if err := deploy(ctx, name, c); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if err := saveChains(*configFile, chains); err != nil { // save after each chain so a later failure keeps progress
				return err
			}
		}
		return nil

	case "send":
		src, err := get(*from)
		if err != nil {
			return err
		}
		dst, err := get(*to)
		if err != nil {
			return err
		}
		msg := strings.Join(fs.Args(), " ")
		if msg == "" || src.Messenger == "" || dst.Messenger == "" {
			return errors.New("need a message and deployed messengers on both chains (run deploy)")
		}
		dstID, err := dst.ID()
		if err != nil {
			return err
		}
		client, auth, err := connect(ctx, src)
		if err != nil {
			return err
		}
		app, err := testmessenger.NewTestMessenger(common.HexToAddress(src.Messenger), client)
		if err != nil {
			return err
		}
		tx, err := app.SendMessage(auth, dstID, common.HexToAddress(dst.Messenger), common.Address{}, big.NewInt(0), big.NewInt(*gas), msg)
		if err != nil {
			return err
		}
		receipt, err := mined(ctx, client, tx)
		if err != nil {
			return err
		}
		fmt.Println("tx:", tx.Hash())
		tm, err := teleportermessenger.NewTeleporterMessenger(teleporterAddr, client)
		if err != nil {
			return err
		}
		for _, l := range receipt.Logs {
			if ev, err := tm.ParseSendCrossChainMessage(*l); err == nil {
				fmt.Printf("messageID: 0x%x\n", ev.MessageID)
			}
		}
		return waitDelivered(ctx, src, dst, msg)

	case "read":
		dst, err := get(*on)
		if err != nil {
			return err
		}
		src, err := get(*from)
		if err != nil {
			return err
		}
		srcID, err := src.ID()
		if err != nil {
			return err
		}
		client, err := ethclient.DialContext(ctx, dst.RPC)
		if err != nil {
			return err
		}
		app, err := testmessenger.NewTestMessenger(common.HexToAddress(dst.Messenger), client)
		if err != nil {
			return err
		}
		sender, msg, err := app.GetCurrentMessage(&bind.CallOpts{Context: ctx}, srcID)
		if err != nil {
			return err
		}
		fmt.Printf("latest message on %s from %s: sender=%s message=%q\n", *on, *from, sender, msg)
		return nil
	}
	return fmt.Errorf("unknown command %q", cmd)
}

// waitDelivered polls the destination app until it holds msg from src, i.e. a relayer delivered it.
// ponytail: compares message text, so resending an identical message passes at once; send unique text.
func waitDelivered(ctx context.Context, src, dst *Chain, msg string) error {
	srcID, err := src.ID()
	if err != nil {
		return err
	}
	client, err := ethclient.DialContext(ctx, dst.RPC)
	if err != nil {
		return err
	}
	app, err := testmessenger.NewTestMessenger(common.HexToAddress(dst.Messenger), client)
	if err != nil {
		return err
	}
	for {
		if _, got, err := app.GetCurrentMessage(&bind.CallOpts{Context: ctx}, srcID); err == nil && got == msg {
			fmt.Println("delivered")
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("not delivered (is the relayer running?): %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// mined waits for tx's receipt, fails if it reverted, then waits until reads at "latest" include its
// block: a receipt can arrive before the block is accepted, and Avalanche serves "latest" from accepted blocks.
func mined(ctx context.Context, client *ethclient.Client, tx *types.Transaction) (*types.Receipt, error) {
	r, err := bind.WaitMined(ctx, client, tx)
	if err != nil {
		return nil, err
	}
	if r.Status != types.ReceiptStatusSuccessful {
		return nil, fmt.Errorf("tx %s reverted", tx.Hash())
	}
	for {
		n, err := client.BlockNumber(ctx)
		if err != nil {
			return nil, err
		}
		if n >= r.BlockNumber.Uint64() {
			return r, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// connect dials the chain and builds a signer from the PRIVATE_KEY env var.
func connect(ctx context.Context, c *Chain) (*ethclient.Client, *bind.TransactOpts, error) {
	key, err := crypto.HexToECDSA(strings.TrimPrefix(os.Getenv("PRIVATE_KEY"), "0x"))
	if err != nil {
		return nil, nil, fmt.Errorf("PRIVATE_KEY: %w", err)
	}
	client, err := ethclient.DialContext(ctx, c.RPC)
	if err != nil {
		return nil, nil, err
	}
	chainID, err := client.ChainID(ctx)
	if err != nil {
		return nil, nil, err
	}
	auth, err := bind.NewKeyedTransactorWithChainID(key, chainID)
	if err != nil {
		return nil, nil, err
	}
	auth.Context = ctx
	return client, auth, nil
}

// deploy puts a TeleporterRegistry (unless one is configured) and a TestMessenger app on the chain.
// ponytail: TestMessenger is ICM's reference send/receive app; swap in your own ITeleporterReceiver contract when you need app logic.
func deploy(ctx context.Context, name string, c *Chain) error {
	client, auth, err := connect(ctx, c)
	if err != nil {
		return err
	}
	if code, err := client.CodeAt(ctx, teleporterAddr, nil); err != nil {
		return err
	} else if len(code) == 0 {
		return fmt.Errorf("TeleporterMessenger not deployed at %s; run `l1 services` first", teleporterAddr)
	}
	if c.Registry == "" {
		addr, tx, _, err := teleporterregistry.DeployTeleporterRegistry(auth, client,
			[]teleporterregistry.ProtocolRegistryEntry{{Version: big.NewInt(1), ProtocolAddress: teleporterAddr}})
		if err != nil {
			return err
		}
		if _, err := mined(ctx, client, tx); err != nil {
			return err
		}
		c.Registry = addr.Hex()
		fmt.Printf("%s: registry %s\n", name, addr)
	}
	addr, tx, _, err := testmessenger.DeployTestMessenger(auth, client, common.HexToAddress(c.Registry), auth.From, big.NewInt(1))
	if err != nil {
		return err
	}
	if _, err := mined(ctx, client, tx); err != nil {
		return err
	}
	c.Messenger = addr.Hex()
	fmt.Printf("%s: messenger %s\n", name, addr)
	return nil
}
