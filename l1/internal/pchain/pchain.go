// Package pchain issues the three P-Chain transactions that create an L1:
// CreateSubnetTx, CreateChainTx and ConvertSubnetToL1Tx.
// Templates: avalanchego wallet/subnet/primary/examples/{create-subnet,create-chain,convert-subnet-to-l1}.
package pchain

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/ava-labs/avalanchego/api/info"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/avalanchego/utils/constants"
	"github.com/ava-labs/avalanchego/utils/crypto/bls"
	"github.com/ava-labs/avalanchego/utils/crypto/secp256k1"
	"github.com/ava-labs/avalanchego/vms/platformvm/platform"
	"github.com/ava-labs/avalanchego/vms/platformvm/signer"
	"github.com/ava-labs/avalanchego/vms/platformvm/warp"
	"github.com/ava-labs/avalanchego/vms/platformvm/warp/message"
	"github.com/ava-labs/avalanchego/vms/platformvm/warp/payload"
	"github.com/ava-labs/avalanchego/vms/secp256k1fx"
	"github.com/ava-labs/avalanchego/wallet/subnet/primary"

	"github.com/ulas96/avalanche-l1/internal/config"
)

// CreateSubnet issues CreateSubnetTx owned 1-of-1 by key. The wallet waits for acceptance.
func CreateSubnet(ctx context.Context, uri string, key *secp256k1.PrivateKey) (ids.ID, error) {
	w, err := primary.MakePWallet(ctx, uri, secp256k1fx.NewKeychain(key), primary.WalletConfig{})
	if err != nil {
		return ids.Empty, err
	}
	tx, err := w.IssueCreateSubnetTx(&secp256k1fx.OutputOwners{Threshold: 1, Addrs: []ids.ShortID{key.Address()}})
	if err != nil {
		return ids.Empty, err
	}
	return tx.ID(), nil
}

// CreateChain issues CreateChainTx for a Subnet-EVM chain on subnetID.
func CreateChain(ctx context.Context, uri string, key *secp256k1.PrivateKey, subnetID ids.ID, genesis []byte, name string) (ids.ID, error) {
	w, err := primary.MakePWallet(ctx, uri, secp256k1fx.NewKeychain(key), primary.WalletConfig{SubnetIDs: []ids.ID{subnetID}})
	if err != nil {
		return ids.Empty, err
	}
	tx, err := w.IssueCreateChainTx(subnetID, genesis, constants.SubnetEVMID, nil, name)
	if err != nil {
		return ids.Empty, err
	}
	return tx.ID(), nil
}

// Validator is one initial L1 validator as read from its node.
type Validator struct {
	NodeID ids.NodeID
	PoP    signer.ProofOfPossession
}

// ReadValidators fetches NodeID + BLS proof of possession from each node's Info API.
func ReadValidators(ctx context.Context, uris []string) ([]Validator, error) {
	vs := make([]Validator, 0, len(uris))
	for _, uri := range uris {
		nodeID, pop, err := info.NewClient(uri).GetNodeID(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", uri, err)
		}
		vs = append(vs, Validator{NodeID: nodeID, PoP: *pop})
	}
	// The P-Chain requires (and the wallet sorts) validators by NodeID bytes; the conversion ID and
	// validation IDs (subnetID.Append(i)) follow that order, so everything downstream must too.
	slices.SortFunc(vs, func(a, b Validator) int { return bytes.Compare(a.NodeID.Bytes(), b.NodeID.Bytes()) })
	return vs, nil
}

// WaitBootstrapped blocks until every node reports the chain as bootstrapped.
func WaitBootstrapped(ctx context.Context, uris []string, chainID ids.ID) error {
	for _, uri := range uris {
		c := info.NewClient(uri)
		for {
			ok, err := c.IsBootstrapped(ctx, chainID.String())
			if err == nil && ok {
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("%s: chain %s not bootstrapped: %w (last error: %v)", uri, chainID, ctx.Err(), err)
			case <-time.After(2 * time.Second):
			}
		}
	}
	return nil
}

// Convert issues ConvertSubnetToL1Tx. IRREVERSIBLE: after it lands the subnet
// owner loses its privileges and the validator manager contract owns the set.
// The deployer key's address receives leftover balances and may deactivate validators.
func Convert(ctx context.Context, uri string, key *secp256k1.PrivateKey, subnetID, managerChainID ids.ID,
	managerAddress []byte, vs []Validator, weight, balance uint64,
) (ids.ID, error) {
	owner := message.PChainOwner{Threshold: 1, Addresses: []ids.ShortID{key.Address()}}
	pvs := make([]*platform.ConvertSubnetToL1Validator, len(vs))
	for i, v := range vs {
		pvs[i] = &platform.ConvertSubnetToL1Validator{
			NodeID:                v.NodeID.Bytes(),
			Weight:                weight,
			Balance:               balance,
			Signer:                v.PoP,
			RemainingBalanceOwner: owner,
			DeactivationOwner:     owner,
		}
	}
	w, err := primary.MakePWallet(ctx, uri, secp256k1fx.NewKeychain(key), primary.WalletConfig{SubnetIDs: []ids.ID{subnetID}})
	if err != nil {
		return ids.Empty, err
	}
	tx, err := w.IssueConvertSubnetToL1Tx(subnetID, managerChainID, managerAddress, pvs)
	if err != nil {
		return ids.Empty, err
	}
	return tx.ID(), nil
}

// ConversionData is what ConvertSubnetToL1Tx committed to; ValidatorManager.initializeValidatorSet
// must be given the same data back. Built from the recorded state, not re-read from nodes.
func ConversionData(subnetID, managerChainID ids.ID, managerAddress []byte, vs []config.Validator) message.SubnetToL1ConversionData {
	d := message.SubnetToL1ConversionData{SubnetID: subnetID, ManagerChainID: managerChainID, ManagerAddress: managerAddress}
	for _, v := range vs {
		var pk [bls.PublicKeyLen]byte
		copy(pk[:], v.BLSPublicKey)
		d.Validators = append(d.Validators, message.SubnetToL1ConversionValidatorData{
			NodeID: v.NodeID.Bytes(), BLSPublicKey: pk, Weight: v.Weight,
		})
	}
	return d
}

// UnsignedConversionMessage builds the P-Chain Warp message attesting the
// conversion. It still needs signatures from the L1's validators.
func UnsignedConversionMessage(networkID uint32, d message.SubnetToL1ConversionData) (*warp.UnsignedMessage, error) {
	id, err := message.SubnetToL1ConversionID(d)
	if err != nil {
		return nil, err
	}
	conv, err := message.NewSubnetToL1Conversion(id)
	if err != nil {
		return nil, err
	}
	call, err := payload.NewAddressedCall(nil, conv.Bytes())
	if err != nil {
		return nil, err
	}
	return warp.NewUnsignedMessage(networkID, constants.PlatformChainID, call.Bytes())
}
