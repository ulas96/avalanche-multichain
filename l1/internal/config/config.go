// Package config holds the per-network launch config (committed, hand-written)
// and the launch state (written by the tool as each step lands).
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/common/hexutil"
)

// Config is config/<network>.json. Everything that ends up in genesis or in
// the validator manager is here, so a diff of this file is a diff of the chain.
type Config struct {
	Network   string `json:"network"`   // "local" or "fuji"
	ChainName string `json:"chainName"` // name in CreateChainTx
	ChainID   uint64 `json:"evmChainId"`

	// API node for P-Chain and Info calls. Empty on local: the first tmpnet node is used.
	APIURI string `json:"apiUri,omitempty"`
	// Node serving the L1's RPC (an RPC node, not a validator, on Fuji). Empty: the first validator.
	L1NodeURI string `json:"l1NodeUri,omitempty"`
	// Info API of each validator, to read NodeID + proof of possession.
	// Empty on local: taken from the tmpnet network.
	ValidatorURIs []string `json:"validatorUris,omitempty"`

	// Genesis
	Alloc     map[common.Address]string `json:"alloc"`     // address -> balance in wei (decimal string)
	FeeConfig json.RawMessage           `json:"feeConfig"` // passed through to Subnet-EVM as-is

	// Validator manager (PoA). Owner is the ProxyAdmin owner and the PoAManager owner.
	Owner                  common.Address `json:"owner"`
	ChurnPeriodSeconds     uint64         `json:"churnPeriodSeconds"`
	MaximumChurnPercentage uint8          `json:"maximumChurnPercentage"`

	// Initial L1 validators
	ValidatorWeight  uint64 `json:"validatorWeight"`
	ValidatorBalance uint64 `json:"validatorBalanceNAVAX"` // prepaid P-Chain fee balance per validator

	// ICM
	RelayerAddress         common.Address `json:"relayerAddress"`
	SignatureAggregatorURL string         `json:"signatureAggregatorUrl"`
}

// State is state/<network>.json: IDs and addresses produced by each step.
type State struct {
	TmpnetDir     string         `json:"tmpnetDir,omitempty"`
	SubnetID      ids.ID         `json:"subnetId"`
	BlockchainID  ids.ID         `json:"blockchainId"`
	ConvertTxID   ids.ID         `json:"convertTxId"`
	ConvertHeight uint64         `json:"convertPChainHeight"` // P-Chain height once the conversion was accepted
	Validators    []Validator    `json:"validators,omitempty"`
	VMImpl        common.Address `json:"validatorManagerImpl"`
	PoAManager    common.Address `json:"poaManager"`
	VMInitialized bool           `json:"validatorSetInitialized"`
}

// Validator records exactly what went into ConvertSubnetToL1Tx, because
// initializeValidatorSet must be called with the same data.
type Validator struct {
	NodeID       ids.NodeID    `json:"nodeId"`
	BLSPublicKey hexutil.Bytes `json:"blsPublicKey"` // 48 bytes
	Weight       uint64        `json:"weight"`
}

func Load(network string) (*Config, *State, error) {
	cfg := &Config{}
	if err := readJSON(filepath.Join("config", network+".json"), cfg); err != nil {
		return nil, nil, err
	}
	st := &State{}
	if err := readJSON(statePath(network), st); err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	return cfg, st, nil
}

func SaveState(network string, st *State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll("state", 0o755); err != nil {
		return err
	}
	return os.WriteFile(statePath(network), append(b, '\n'), 0o644)
}

func GenesisPath(network string) string { return filepath.Join("genesis", network+".json") }

func statePath(network string) string { return filepath.Join("state", network+".json") }

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
