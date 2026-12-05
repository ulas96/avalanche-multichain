// Package genesis builds the Subnet-EVM genesis in the same shape the Builder
// Console produces (ava-labs/builders-hub components/toolbox/components/genesis/genGenesis.ts):
// warp and the native minter (owner as admin, for ICTT) on, the validator manager proxy and its ProxyAdmin pre-deployed, and the
// TeleporterMessenger pre-installed at its universal address.
package genesis

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math/big"

	"github.com/ava-labs/libevm/common"

	"github.com/ulas96/avalanche-l1/internal/config"
)

// Fixed addresses used by the Builder Console, so its tools work on this chain too.
var (
	ProxyAddress        = common.HexToAddress("0xfacade0000000000000000000000000000000000")
	ProxyAdminAddress   = common.HexToAddress("0xdad0000000000000000000000000000000000000")
	TeleporterMessenger = common.HexToAddress("0x253b2784c75e510dD0fF1da844684a1aC0aa5fcf")
	uninitializedImpl   = common.HexToAddress("0x1212121212121212121212121212121212121212")
)

// EIP-1967 slots.
var (
	implSlot  = common.HexToHash("0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc")
	adminSlot = common.HexToHash("0xb53127684a568b3173ae13b9f8a6016e243e63b6e8ee1178d6a717850b5d6103")
)

// Runtime bytecode copied from builders-hub contracts/openzeppelin-4.9/compiled and
// contracts/icm-contracts/compiled (deployedBytecode.object).
var (
	//go:embed bytecode/TransparentUpgradeableProxy.hex
	proxyCode string
	//go:embed bytecode/ProxyAdmin.hex
	proxyAdminCode string
	//go:embed bytecode/TeleporterMessenger.hex
	teleporterCode string
)

type account struct {
	Balance string                      `json:"balance"`
	Code    string                      `json:"code,omitempty"`
	Nonce   string                      `json:"nonce,omitempty"`
	Storage map[common.Hash]common.Hash `json:"storage,omitempty"`
}

// Build returns the genesis JSON. timestamp is the genesis time and the warp
// activation time; pass a fixed value so the file is reproducible.
func Build(cfg *config.Config, timestamp uint64) ([]byte, error) {
	var fee struct {
		GasLimit uint64 `json:"gasLimit"`
	}
	if err := json.Unmarshal(cfg.FeeConfig, &fee); err != nil || fee.GasLimit == 0 {
		return nil, fmt.Errorf("feeConfig.gasLimit must be set: %v", err)
	}
	if cfg.ChainID == 0 {
		return nil, fmt.Errorf("evmChainId must be set (check chainlist.org that it is unused)")
	}
	if cfg.Owner == (common.Address{}) || cfg.RelayerAddress == (common.Address{}) {
		return nil, fmt.Errorf("owner and relayerAddress must be set")
	}

	alloc := map[common.Address]account{}
	for addr, wei := range cfg.Alloc {
		b, ok := new(big.Int).SetString(wei, 10)
		if !ok {
			return nil, fmt.Errorf("alloc %s: bad balance %q", addr, wei)
		}
		alloc[addr] = account{Balance: "0x" + b.Text(16)}
	}
	if _, ok := alloc[cfg.RelayerAddress]; !ok {
		return nil, fmt.Errorf("relayerAddress %s needs an alloc entry so it can pay for deliveries", cfg.RelayerAddress)
	}

	alloc[ProxyAddress] = account{
		Balance: "0x0", Code: proxyCode, Nonce: "0x1",
		Storage: map[common.Hash]common.Hash{
			implSlot:  common.BytesToHash(uninitializedImpl.Bytes()),
			adminSlot: common.BytesToHash(ProxyAdminAddress.Bytes()),
		},
	}
	alloc[ProxyAdminAddress] = account{
		Balance: "0x0", Code: proxyAdminCode, Nonce: "0x1",
		Storage: map[common.Hash]common.Hash{{}: common.BytesToHash(cfg.Owner.Bytes())},
	}
	one := common.BigToHash(big.NewInt(1))
	alloc[TeleporterMessenger] = account{
		Balance: "0x0", Code: teleporterCode, Nonce: "0x1",
		// ReentrancyGuards: _sendEntered and _receiveEntered start at _NOT_ENTERED (1).
		Storage: map[common.Hash]common.Hash{common.BigToHash(big.NewInt(0)): one, one: one},
	}

	g := map[string]any{
		"config": map[string]any{
			"chainId":   cfg.ChainID,
			"feeConfig": cfg.FeeConfig,
			"warpConfig": map[string]any{
				"blockTimestamp":               timestamp,
				"quorumNumerator":              67,
				"requirePrimaryNetworkSigners": true,
			},
			// ICTT's NativeTokenRemote mints the L1's native coin through this precompile; the owner
			// (admin) grants it minter rights after deploying it (ictt deploy-remote).
			"contractNativeMinterConfig": map[string]any{
				"blockTimestamp": timestamp,
				"adminAddresses": []common.Address{cfg.Owner},
			},
		},
		"alloc":      alloc,
		"nonce":      "0x0",
		"timestamp":  fmt.Sprintf("0x%x", timestamp),
		"extraData":  "0x",
		"gasLimit":   fmt.Sprintf("0x%x", fee.GasLimit), // must equal feeConfig.gasLimit
		"difficulty": "0x0",
		"mixHash":    common.Hash{},
		"coinbase":   common.Address{},
		"number":     "0x0",
		"gasUsed":    "0x0",
		"parentHash": common.Hash{},
	}
	return json.MarshalIndent(g, "", "  ")
}
