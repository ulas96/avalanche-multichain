// Package evm holds the EVM-side launch steps: validator manager setup on the L1
// and Teleporter (ICM) deploy and messaging.
package evm

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"time"

	"github.com/ava-labs/avalanchego/graft/subnet-evm/accounts/abi/bind"
	"github.com/ava-labs/avalanchego/graft/subnet-evm/ethclient"
	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/core/types"
	"github.com/ava-labs/libevm/crypto"
)

// Chain is one EVM chain plus the key that signs on it.
type Chain struct {
	ethclient.Client
	ID   *big.Int
	Key  *ecdsa.PrivateKey
	Addr common.Address
}

// RPCURL is the standard AvalancheGo EVM endpoint for a chain (ID or alias such as "C") on a node.
func RPCURL(nodeURI, chain string) string {
	return fmt.Sprintf("%s/ext/bc/%s/rpc", nodeURI, chain)
}

func Dial(ctx context.Context, url string, key *ecdsa.PrivateKey) (*Chain, error) {
	c, err := ethclient.DialContext(ctx, url)
	if err != nil {
		return nil, err
	}
	id, err := c.ChainID(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	return &Chain{Client: c, ID: id, Key: key, Addr: crypto.PubkeyToAddress(key.PublicKey)}, nil
}

// Opts sets fee caps explicitly so bind never needs to decode a block header
// (C-Chain and Subnet-EVM headers carry different extra fields).
func (c *Chain) Opts(ctx context.Context) (*bind.TransactOpts, error) {
	o, err := bind.NewKeyedTransactorWithChainID(c.Key, c.ID)
	if err != nil {
		return nil, err
	}
	tip, err := c.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, err
	}
	price, err := c.SuggestGasPrice(ctx)
	if err != nil {
		return nil, err
	}
	o.Context = ctx
	o.GasTipCap = tip
	o.GasFeeCap = new(big.Int).Mul(price, big.NewInt(2))
	return o, nil
}

// Wait waits for tx to be mined and fails if it reverted.
func (c *Chain) Wait(ctx context.Context, tx *types.Transaction) (*types.Receipt, error) {
	r, err := bind.WaitMined(ctx, c, tx)
	if err != nil {
		return nil, err
	}
	if r.Status != types.ReceiptStatusSuccessful {
		return r, fmt.Errorf("tx %s reverted", tx.Hash())
	}
	// A receipt can arrive before its block is accepted, while reads at "latest" (the next tx's
	// AcceptedNonceAt, gas estimates, state checks) only see accepted blocks: wait for it.
	for {
		n, err := c.BlockNumber(ctx)
		if err != nil {
			return r, err
		}
		if n >= r.BlockNumber.Uint64() {
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Send signs and sends a dynamic-fee tx (used where bind can't express the tx, e.g. Warp predicates).
func (c *Chain) Send(ctx context.Context, to *common.Address, value *big.Int, data []byte, gas uint64, al types.AccessList) (*types.Receipt, error) {
	o, err := c.Opts(ctx)
	if err != nil {
		return nil, err
	}
	nonce, err := c.AcceptedNonceAt(ctx, c.Addr) // every caller waits for its previous tx
	if err != nil {
		return nil, err
	}
	if value == nil {
		value = new(big.Int)
	}
	tx, err := types.SignNewTx(c.Key, types.LatestSignerForChainID(c.ID), &types.DynamicFeeTx{
		ChainID: c.ID, Nonce: nonce, To: to, Value: value, Data: data, Gas: gas,
		GasTipCap: o.GasTipCap, GasFeeCap: o.GasFeeCap, AccessList: al,
	})
	if err != nil {
		return nil, err
	}
	if err := c.SendTransaction(ctx, tx); err != nil {
		return nil, err
	}
	return c.Wait(ctx, tx)
}
