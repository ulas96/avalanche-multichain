package genesis

import (
	"encoding/json"
	"testing"

	"github.com/ava-labs/avalanchego/graft/subnet-evm/core"
	"github.com/ava-labs/avalanchego/graft/subnet-evm/params"
	"github.com/ava-labs/avalanchego/graft/subnet-evm/params/extras"
	"github.com/ava-labs/avalanchego/graft/subnet-evm/plugin/evm"
	"github.com/ava-labs/avalanchego/graft/subnet-evm/precompile/contracts/nativeminter"
	"github.com/ava-labs/avalanchego/graft/subnet-evm/precompile/contracts/warp"
	"github.com/ava-labs/avalanchego/snow"
	"github.com/ava-labs/avalanchego/upgrade"
	"github.com/ava-labs/libevm/common"

	"github.com/ulas96/avalanche-l1/internal/config"

	_ "github.com/ava-labs/avalanchego/graft/subnet-evm/precompile/registry"
)

func TestMain(m *testing.M) {
	evm.RegisterAllLibEVMExtras()
	m.Run()
}

// The genesis must pass the same parse + Verify that Subnet-EVM runs at chain start
// (plugin/evm/vm.go parseGenesis), with warp on and the Console pre-deploys present.
func TestBuildParsesWithSubnetEVM(t *testing.T) {
	t.Chdir("../..")
	cfg, _, err := config.Load("local")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Build(cfg, 1_700_000_000)
	if err != nil {
		t.Fatal(err)
	}

	g := new(core.Genesis)
	if err := json.Unmarshal(b, g); err != nil {
		t.Fatal(err)
	}
	extra := params.GetExtra(g.Config)
	extra.AvalancheContext = extras.AvalancheContext{SnowCtx: &snow.Context{NetworkUpgrades: upgrade.Default}}
	extra.SetDefaults(upgrade.Default)
	if err := g.Verify(); err != nil { // also checks header gasLimit == feeConfig.gasLimit
		t.Fatal(err)
	}

	w, ok := extra.GenesisPrecompiles[warp.ConfigKey].(*warp.Config)
	if !ok || w.QuorumNumerator != 67 || !w.RequirePrimaryNetworkSigners {
		t.Fatalf("warp config = %+v", extra.GenesisPrecompiles[warp.ConfigKey])
	}
	m, ok := extra.GenesisPrecompiles[nativeminter.ConfigKey].(*nativeminter.Config)
	if !ok || len(m.AdminAddresses) != 1 || m.AdminAddresses[0] != cfg.Owner {
		t.Fatalf("native minter config = %+v, want owner %s as admin", extra.GenesisPrecompiles[nativeminter.ConfigKey], cfg.Owner)
	}
	if g.Config.ChainID.Uint64() != cfg.ChainID {
		t.Fatalf("chainId = %v", g.Config.ChainID)
	}
	for _, a := range []common.Address{ProxyAddress, ProxyAdminAddress, TeleporterMessenger} {
		if len(g.Alloc[a].Code) == 0 {
			t.Fatalf("no code at %s", a)
		}
	}
	if got := common.BytesToAddress(g.Alloc[ProxyAdminAddress].Storage[common.Hash{}].Bytes()); got != cfg.Owner {
		t.Fatalf("ProxyAdmin owner = %s, want %s", got, cfg.Owner)
	}
	if g.Alloc[cfg.RelayerAddress].Balance.Sign() == 0 {
		t.Fatal("relayer has no genesis balance")
	}
}

// The committed Fuji config is a template: genesis must refuse its unset chain ID, owner and relayer.
func TestBuildRejectsUnfilledConfig(t *testing.T) {
	t.Chdir("../..")
	cfg, _, err := config.Load("fuji")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(cfg, 1_700_000_000); err == nil {
		t.Fatal("built a genesis from the unfilled fuji template")
	}
}
