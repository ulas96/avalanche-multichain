package main

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/libevm"
	"github.com/ava-labs/libevm/accounts/abi"
	"github.com/ava-labs/libevm/accounts/abi/bind"
	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/core/types"
	"github.com/ava-labs/libevm/crypto"
	"github.com/ava-labs/libevm/ethclient"
)

type chain struct {
	*ethclient.Client
	name    string
	rpc     string
	chainID *big.Int
	bcID    ids.ID // Avalanche blockchain ID; [32]byte is the hex form, String() the CB58 form
}

type app struct {
	home, remote *chain
	key          *ecdsa.PrivateKey // deployer: needs gas on both chains
	minterKey    *ecdsa.PrivateKey // native-minter admin on the L1
	me           common.Address
	manager      common.Address // teleporterManager = owner of both transferrers
	homeRegistry common.Address
	st           *state
}

func newApp() *app {
	a := &app{st: loadState()}
	a.home = dial("home", env("HOME_RPC", fromChains("cchain", "rpc", "https://api.avax-test.network/ext/bc/C/rpc")))
	remote := env("REMOTE_RPC", fromChains("l1", "rpc", ""))
	if remote == "" {
		log.Fatal("REMOTE_RPC is not set and CHAINS has no l1.rpc (see .env.example)")
	}
	a.remote = dial("L1", remote)
	a.key = parseKey("PRIVATE_KEY", mustEnv("PRIVATE_KEY"))
	a.minterKey = a.key
	if k := env("MINTER_ADMIN_KEY", ""); k != "" {
		a.minterKey = parseKey("MINTER_ADMIN_KEY", k)
	}
	a.me = crypto.PubkeyToAddress(a.key.PublicKey)
	a.manager = envAddr("MANAGER", a.me)
	a.homeRegistry = envAddr("HOME_REGISTRY", common.HexToAddress(fromChains("cchain", "registry", "0xF86Cb19Ad8405AEFa7d09C778215D2Cb6eBfB228")))
	return a
}

func parseKey(name, hex string) *ecdsa.PrivateKey {
	k, err := crypto.HexToECDSA(strings.TrimPrefix(hex, "0x"))
	if err != nil {
		log.Fatalf("%s: %v", name, err)
	}
	return k
}

func dial(name, rpc string) *chain {
	c, err := ethclient.Dial(rpc)
	if err != nil {
		log.Fatalf("%s: dial %s: %v", name, rpc, err)
	}
	ch := &chain{Client: c, name: name, rpc: rpc}
	if ch.chainID, err = c.ChainID(ctx()); err != nil {
		log.Fatalf("%s: chain ID from %s: %v", name, rpc, err)
	}
	// Warp precompile getBlockchainID(): selector 0x4213cf78.
	out, err := c.CallContract(ctx(), ethereum.CallMsg{To: &warpAddr, Data: common.FromHex("0x4213cf78")}, nil)
	if err != nil || len(out) != 32 {
		log.Fatalf("%s: Warp getBlockchainID failed (is Warp enabled on this chain?): %v", name, err)
	}
	copy(ch.bcID[:], out)
	return ch
}

// ponytail: no per-call timeouts on reads; Ctrl-C is the timeout for a CLI.
func ctx() context.Context { return context.Background() }

// transact signs with key, sends, waits for the receipt and fails unless it succeeded.
func transact(c *chain, key *ecdsa.PrivateKey, value *big.Int, what string,
	send func(*bind.TransactOpts) (*types.Transaction, error),
) *types.Receipt {
	opts, err := bind.NewKeyedTransactorWithChainID(key, c.chainID)
	must(err)
	opts.Value = value
	tx, err := send(opts)
	if err != nil {
		log.Fatalf("%s on %s: %v", what, c.name, err)
	}
	return wait(c, tx, what)
}

func wait(c *chain, tx *types.Transaction, what string) *types.Receipt {
	fmt.Printf("  tx  %s on %s: %s\n", what, c.name, tx.Hash())
	wctx, cancel := context.WithTimeout(ctx(), 3*time.Minute)
	defer cancel()
	r, err := bind.WaitMined(wctx, c, tx)
	must(err)
	if r.Status != types.ReceiptStatusSuccessful {
		log.Fatalf("%s on %s reverted: %s", what, c.name, tx.Hash())
	}
	// The receipt can arrive before its block is accepted, while reads at "latest" only see accepted
	// blocks: wait for it so the step's own checks see the tx's effects.
	for {
		n, err := c.BlockNumber(wctx)
		must(err)
		if n >= r.BlockNumber.Uint64() {
			return r
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// sendValue sends plain native coin.
func sendValue(c *chain, key *ecdsa.PrivateKey, to common.Address, amount *big.Int, what string) {
	bc := bind.NewBoundContract(to, abi.ABI{}, c, c, c)
	transact(c, key, amount, what, func(o *bind.TransactOpts) (*types.Transaction, error) { return bc.Transfer(o) })
}

// units converts a decimal string ("10", "1.5") to the token's smallest unit.
func units(s string, decimals uint8) (*big.Int, error) {
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return nil, fmt.Errorf("%q is not a positive number", s)
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)))
	if !r.IsInt() {
		return nil, fmt.Errorf("%q has more than %d decimals", s, decimals)
	}
	return r.Num(), nil
}

func mustUnits(envKey, def string, decimals uint8) *big.Int {
	v, err := units(env(envKey, def), decimals)
	if err != nil {
		log.Fatalf("%s: %v", envKey, err)
	}
	return v
}

// scale converts an amount between home and remote units the way ICTT does.
func scale(amount, multiplier *big.Int, multiply bool) *big.Int {
	if multiply {
		return new(big.Int).Mul(amount, multiplier)
	}
	return new(big.Int).Div(amount, multiplier)
}

// poll retries until done returns true. Cross-chain steps only finish once the relayer delivers.
func poll(what string, done func() bool) {
	fmt.Printf("  ..  waiting for %s (relayer delivery)\n", what)
	for end := time.Now().Add(5 * time.Minute); time.Now().Before(end); time.Sleep(5 * time.Second) {
		if done() {
			return
		}
	}
	log.Fatalf("timed out waiting for %s: check the relayer's logs and /health, and that it covers this direction", what)
}

func fetch(url string) string {
	resp, err := http.Get(url) //nolint:gosec // fixed GitHub release URL
	must(err)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Fatalf("GET %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(resp.Body)
	must(err)
	return strings.TrimSpace(string(b))
}
