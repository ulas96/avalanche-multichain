package evm

import (
	"context"
	_ "embed"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ava-labs/avalanchego/graft/subnet-evm/accounts/abi/bind"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/core/types"

	"github.com/ulas96/avalanche-l1/internal/contracts/teleportermessenger"
)

// Teleporter v1.0.0 keyless (Nick's method) deployment, from the icm-contracts v1.0.0 release assets.
var (
	//go:embed teleporter/TeleporterMessenger_Deployment_Transaction_v1.0.0.txt
	teleporterDeployTx string
	//go:embed teleporter/TeleporterMessenger_Deployer_Address_v1.0.0.txt
	teleporterDeployer string
	//go:embed teleporter/TeleporterMessenger_Contract_Address_v1.0.0.txt
	teleporterAddress string

	Teleporter = common.HexToAddress(strings.TrimSpace(teleporterAddress))
)

// 4,000,000 gas at 2,500 gwei, as encoded in the keyless tx.
var teleporterDeployCost = new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18))

// EnsureTeleporter deploys TeleporterMessenger at its universal address if the chain lacks it.
// The keyless tx is not replay-protected, so the chain must allow unprotected txs
// (local tmpnet C-Chain: "allow-unprotected-txs": true). Fuji and Mainnet C-Chains already have it.
func EnsureTeleporter(ctx context.Context, c *Chain) error {
	code, err := c.CodeAt(ctx, Teleporter, nil)
	if err != nil || len(code) > 0 {
		return err
	}
	deployer := common.HexToAddress(strings.TrimSpace(teleporterDeployer))
	if _, err := c.Send(ctx, &deployer, teleporterDeployCost, nil, 21_000, nil); err != nil {
		return fmt.Errorf("fund Teleporter deployer: %w", err)
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(common.FromHex(strings.TrimSpace(teleporterDeployTx))); err != nil {
		return err
	}
	if err := c.SendTransaction(ctx, tx); err != nil {
		return fmt.Errorf("send Teleporter deploy tx: %w", err)
	}
	_, err = c.Wait(ctx, tx)
	return err
}

// SendMessage sends a Teleporter message from src to an address on dst and
// returns its message ID. No relayer fee: our own relayer delivers it.
func SendMessage(ctx context.Context, src *Chain, dst ids.ID, to common.Address, msg []byte) ([32]byte, error) {
	t, err := teleportermessenger.NewTeleporterMessenger(Teleporter, src)
	if err != nil {
		return [32]byte{}, err
	}
	o, err := src.Opts(ctx)
	if err != nil {
		return [32]byte{}, err
	}
	tx, err := t.SendCrossChainMessage(o, teleportermessenger.TeleporterMessageInput{
		DestinationBlockchainID: dst,
		DestinationAddress:      to,
		FeeInfo:                 teleportermessenger.TeleporterFeeInfo{Amount: new(big.Int)},
		RequiredGasLimit:        big.NewInt(100_000),
		Message:                 msg,
	})
	if err != nil {
		return [32]byte{}, err
	}
	r, err := src.Wait(ctx, tx)
	if err != nil {
		return [32]byte{}, err
	}
	for _, l := range r.Logs {
		if ev, err := t.ParseSendCrossChainMessage(*l); err == nil {
			return ev.MessageID, nil
		}
	}
	return [32]byte{}, fmt.Errorf("no SendCrossChainMessage event in %s", tx.Hash())
}

// WaitDelivered polls dst's messenger until the relayer has delivered id.
func WaitDelivered(ctx context.Context, dst *Chain, id [32]byte) error {
	t, err := teleportermessenger.NewTeleporterMessenger(Teleporter, dst)
	if err != nil {
		return err
	}
	for {
		ok, err := t.MessageReceived(&bind.CallOpts{Context: ctx}, id)
		if err == nil && ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("message %x not delivered: %w (last error: %v)", id, ctx.Err(), err)
		case <-time.After(time.Second):
		}
	}
}
