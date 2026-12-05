// Command l1 launches a permissioned (PoA) Subnet-EVM L1 with an ICM relayer to the C-Chain.
//
// Steps, in order (each is idempotent and records its output in state/<network>.json):
//
//	l1 genesis                 write genesis/<network>.json from config/<network>.json
//	l1 local-up                start a 2-node tmpnet network (local only)
//	l1 create                  CreateSubnetTx + CreateChainTx, then nodes track the subnet
//	l1 services                write signature-aggregator + relayer configs; deploy Teleporter on the C-Chain if missing
//	l1 convert -yes            ConvertSubnetToL1Tx (IRREVERSIBLE)
//	l1 init-vm                 deploy + initialize the ValidatorManager, initializeValidatorSet, hand ownership to a PoAManager
//	l1 msg                     send a Teleporter message L1 -> C-Chain and back, wait for both deliveries
//	l1 status                  print state and each validator's P-Chain balance
//	l1 account                 print the P-Chain and EVM addresses of the deploying key
//	l1 local-down              stop the tmpnet network
//
// Keys come from the environment or .env: PRIVATE_KEY for every role, or PCHAIN_KEY, EVM_KEY and
// RELAYER_KEY per role (hex or PrivateKey-...). On local they default to the EWOQ and Hardhat test keys.
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ava-labs/avalanchego/api/info"
	avagoconfig "github.com/ava-labs/avalanchego/config"
	avagogenesis "github.com/ava-labs/avalanchego/genesis"
	"github.com/ava-labs/avalanchego/graft/subnet-evm/plugin/evm"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/avalanchego/tests"
	"github.com/ava-labs/avalanchego/tests/fixture/tmpnet"
	"github.com/ava-labs/avalanchego/utils/constants"
	"github.com/ava-labs/avalanchego/utils/crypto/secp256k1"
	"github.com/ava-labs/avalanchego/utils/formatting/address"
	"github.com/ava-labs/avalanchego/utils/logging"
	"github.com/ava-labs/avalanchego/utils/units"
	"github.com/ava-labs/avalanchego/vms/platformvm"
	"github.com/ava-labs/avalanchego/vms/platformvm/warp/message"
	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/crypto"

	"github.com/ulas96/avalanche-l1/internal/config"
	"github.com/ulas96/avalanche-l1/internal/contracts/validatormanager"
	l1evm "github.com/ulas96/avalanche-l1/internal/evm"
	"github.com/ulas96/avalanche-l1/internal/genesis"
	"github.com/ulas96/avalanche-l1/internal/pchain"
)

var (
	network = flag.String("network", "local", "config/<network>.json to use")
	yes     = flag.Bool("yes", false, "confirm the irreversible convert step")
	avago   = flag.String("avalanchego", "bin/avalanchego", "local-up: avalanchego binary")
	plugins = flag.String("plugins", "bin/plugins", "local-up: plugin dir holding the Subnet-EVM binary")
)

func main() {
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: l1 [-network local|fuji] account|genesis|local-up|create|services|convert|init-vm|msg|status|local-down")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	if err := loadDotEnv(); err != nil {
		log.Fatalf(".env: %v", err)
	}
	evm.RegisterAllLibEVMExtras()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if err := run(ctx, flag.Arg(0)); err != nil {
		log.Fatalf("%s: %v", flag.Arg(0), err)
	}
}

type env struct {
	cfg *config.Config
	st  *config.State
}

func run(ctx context.Context, cmd string) error {
	cfg, st, err := config.Load(*network)
	if err != nil {
		return err
	}
	e := &env{cfg, st}
	switch cmd {
	case "genesis":
		return e.genesis()
	case "local-up":
		return e.localUp(ctx)
	case "local-down":
		return tmpnet.StopNetwork(ctx, tests.NewDefaultLogger(""), st.TmpnetDir)
	case "create":
		return e.create(ctx)
	case "services":
		return e.services(ctx)
	case "convert":
		return e.convert(ctx)
	case "init-vm":
		return e.initVM(ctx)
	case "msg":
		return e.msg(ctx)
	case "status":
		return e.status(ctx)
	case "account":
		return e.account()
	}
	return fmt.Errorf("unknown command %q", cmd)
}

// Relayer ports; its health check is http://localhost:8085/health.
const relayerAPIPort, relayerMetricsPort = 8085, 9090

func (e *env) save() error { return config.SaveState(*network, e.st) }

func (e *env) genesis() error {
	p := config.GenesisPath(*network)
	if _, err := os.Stat(p); err == nil {
		return fmt.Errorf("%s exists; genesis is frozen once written (delete it to regenerate)", p)
	}
	b, err := genesis.Build(e.cfg, uint64(time.Now().Unix()))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	log.Printf("wrote %s", p)
	return os.WriteFile(p, append(b, '\n'), 0o644)
}

// localUp starts a fresh 2-node network. Its state replaces any previous local state.
func (e *env) localUp(ctx context.Context) error {
	if e.cfg.Network != "local" {
		return fmt.Errorf("local-up only runs with -network local")
	}
	avagoPath, err := filepath.Abs(*avago)
	if err != nil {
		return err
	}
	pluginDir, err := filepath.Abs(*plugins)
	if err != nil {
		return err
	}
	tn := &tmpnet.Network{
		Owner: "avalanche-l1",
		Nodes: tmpnet.NewNodesOrPanic(2),
		DefaultRuntimeConfig: tmpnet.NodeRuntimeConfig{Process: &tmpnet.ProcessRuntimeConfig{
			AvalancheGoPath: avagoPath, PluginDir: pluginDir, ReuseDynamicPorts: true,
		}},
		// Teleporter's keyless deploy tx is not replay-protected.
		PrimaryChainConfigs: map[string]tmpnet.ConfigMap{"C": {"allow-unprotected-txs": true}},
	}
	// An aggregator or relayer from a previous run would answer for the wrong network.
	aggURL, err := url.Parse(e.cfg.SignatureAggregatorURL)
	if err != nil {
		return err
	}
	aggPort, _ := strconv.Atoi(aggURL.Port())
	for _, port := range []int{aggPort, aggPort + 1, relayerAPIPort, relayerMetricsPort} {
		l, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			return fmt.Errorf("port %d is in use (a previous `make local-run`?): run `make local-down` first", port)
		}
		l.Close()
	}
	// The network this replaces in state/local.json would otherwise keep running, orphaned.
	if e.st.TmpnetDir != "" {
		if err := tmpnet.StopNetwork(ctx, logging.NoLog{}, e.st.TmpnetDir); err != nil {
			log.Printf("previous network %s not stopped: %v", e.st.TmpnetDir, err)
		}
	}
	// A new network means new chain IDs: drop the old relayer/aggregator configs and relayer checkpoints.
	if err := os.RemoveAll(filepath.Join("deploy", "local")); err != nil {
		return err
	}
	if err := tmpnet.BootstrapNewNetwork(ctx, tests.NewDefaultLogger(""), tn, ""); err != nil {
		return err
	}
	e.st = &config.State{TmpnetDir: tn.Dir}
	log.Printf("network up at %s; nodes: %v", tn.Dir, nodeURIs(tn))
	return e.save()
}

func nodeURIs(net *tmpnet.Network) []string {
	uris := make([]string, len(net.Nodes))
	for i, n := range net.Nodes {
		uris[i] = n.GetAccessibleURI()
	}
	return uris
}

// apiURI is the node used for P-Chain, Info and C-Chain calls; validatorURIs are the initial L1 validators.
func (e *env) apiURI(ctx context.Context) (string, error) {
	if e.cfg.APIURI != "" {
		return e.cfg.APIURI, nil
	}
	uris, err := e.validatorURIs(ctx)
	if err != nil {
		return "", err
	}
	return uris[0], nil
}

// l1URI is the node used for the L1's own RPC and proposervm API: cfg.L1NodeURI (an RPC node)
// or the first validator. The public API node used for P-Chain/C-Chain calls does not track the L1.
func (e *env) l1URI(ctx context.Context) (string, error) {
	if e.cfg.L1NodeURI != "" {
		return e.cfg.L1NodeURI, nil
	}
	uris, err := e.validatorURIs(ctx)
	if err != nil {
		return "", err
	}
	return uris[0], nil
}

func (e *env) validatorURIs(ctx context.Context) ([]string, error) {
	if len(e.cfg.ValidatorURIs) > 0 {
		return e.cfg.ValidatorURIs, nil
	}
	if e.st.TmpnetDir == "" {
		return nil, fmt.Errorf("no validatorUris in config and no tmpnet network (run local-up)")
	}
	net, err := tmpnet.ReadNetwork(ctx, tests.NewDefaultLogger(""), e.st.TmpnetDir)
	if err != nil {
		return nil, err
	}
	return nodeURIs(net), nil
}

func (e *env) create(ctx context.Context) error {
	uri, err := e.apiURI(ctx)
	if err != nil {
		return err
	}
	key, err := pchainKey()
	if err != nil {
		return err
	}
	if e.st.SubnetID == ids.Empty {
		if e.st.SubnetID, err = pchain.CreateSubnet(ctx, uri, key); err != nil {
			return err
		}
		log.Printf("subnet %s", e.st.SubnetID)
		if err := e.save(); err != nil {
			return err
		}
	}
	if e.st.BlockchainID == ids.Empty {
		g, err := os.ReadFile(config.GenesisPath(*network))
		if err != nil {
			return fmt.Errorf("%w (run genesis first)", err)
		}
		if e.st.BlockchainID, err = pchain.CreateChain(ctx, uri, key, e.st.SubnetID, g, e.cfg.ChainName); err != nil {
			return err
		}
		log.Printf("blockchain %s", e.st.BlockchainID)
		if err := e.save(); err != nil {
			return err
		}
	}

	if e.st.TmpnetDir != "" {
		net, err := tmpnet.ReadNetwork(ctx, tests.NewDefaultLogger(""), e.st.TmpnetDir)
		if err != nil {
			return err
		}
		if net.Nodes[0].Flags[avagoconfig.TrackSubnetsKey] != e.st.SubnetID.String() {
			for _, n := range net.Nodes {
				n.Flags[avagoconfig.TrackSubnetsKey] = e.st.SubnetID.String()
			}
			log.Printf("restarting nodes with --track-subnets=%s", e.st.SubnetID)
			if err := net.Restart(ctx); err != nil {
				return err
			}
		}
	} else {
		log.Printf("set --track-subnets=%s on every validator and restart it; waiting for the chain to bootstrap", e.st.SubnetID)
	}
	uris, err := e.validatorURIs(ctx)
	if err != nil {
		return err
	}
	if err := pchain.WaitBootstrapped(ctx, uris, e.st.BlockchainID); err != nil {
		return err
	}
	l1uri, err := e.l1URI(ctx)
	if err != nil {
		return err
	}
	log.Printf("L1 RPC: %s", l1evm.RPCURL(l1uri, e.st.BlockchainID.String()))
	return nil
}

func (e *env) convert(ctx context.Context) error {
	if e.st.BlockchainID == ids.Empty {
		return fmt.Errorf("run create first")
	}
	if e.st.ConvertTxID != ids.Empty {
		log.Printf("already converted in tx %s", e.st.ConvertTxID)
		return nil
	}
	uri, err := e.apiURI(ctx)
	if err != nil {
		return err
	}
	uris, err := e.validatorURIs(ctx)
	if err != nil {
		return err
	}
	vs, err := pchain.ReadValidators(ctx, uris)
	if err != nil {
		return err
	}
	key, err := pchainKey()
	if err != nil {
		return err
	}

	fmt.Printf("ConvertSubnetToL1Tx — IRREVERSIBLE\n  subnet            %s\n  manager chain     %s\n  manager address   %s\n  owner (P-Chain)   %s\n",
		e.st.SubnetID, e.st.BlockchainID, genesis.ProxyAddress, key.Address())
	for _, v := range vs {
		fmt.Printf("  validator %s  weight %d  balance %.3f AVAX  bls %x\n",
			v.NodeID, e.cfg.ValidatorWeight, float64(e.cfg.ValidatorBalance)/float64(units.Avax), v.PoP.PublicKey)
	}
	if !*yes {
		return fmt.Errorf("re-run with -yes to submit")
	}

	if e.st.ConvertTxID, err = pchain.Convert(ctx, uri, key, e.st.SubnetID, e.st.BlockchainID, genesis.ProxyAddress.Bytes(),
		vs, e.cfg.ValidatorWeight, e.cfg.ValidatorBalance); err != nil {
		return err
	}
	if e.st.ConvertHeight, err = platformvm.NewClient(uri).GetHeight(ctx); err != nil {
		return err
	}
	e.st.Validators = nil
	for _, v := range vs {
		e.st.Validators = append(e.st.Validators, config.Validator{NodeID: v.NodeID, BLSPublicKey: v.PoP.PublicKey[:], Weight: e.cfg.ValidatorWeight})
	}
	log.Printf("converted in tx %s", e.st.ConvertTxID)
	return e.save()
}

func (e *env) initVM(ctx context.Context) error {
	if e.st.ConvertTxID == ids.Empty {
		return fmt.Errorf("run convert first")
	}
	uri, err := e.apiURI(ctx)
	if err != nil {
		return err
	}
	l1, l1uri, err := e.dialL1(ctx)
	if err != nil {
		return err
	}
	proxy := genesis.ProxyAddress

	if e.st.VMImpl == (common.Address{}) {
		if e.st.VMImpl, err = l1evm.DeployValidatorManager(ctx, l1, proxy, genesis.ProxyAdminAddress, validatormanager.ValidatorManagerSettings{
			Admin:                  l1.Addr, // handed to the PoAManager below
			SubnetID:               e.st.SubnetID,
			ChurnPeriodSeconds:     e.cfg.ChurnPeriodSeconds,
			MaximumChurnPercentage: e.cfg.MaximumChurnPercentage,
		}); err != nil {
			return err
		}
		log.Printf("ValidatorManager implementation %s behind proxy %s", e.st.VMImpl, proxy)
		if err := e.save(); err != nil {
			return err
		}
	}

	if !e.st.VMInitialized {
		networkID, err := info.NewClient(uri).GetNetworkID(ctx)
		if err != nil {
			return err
		}
		data := pchain.ConversionData(e.st.SubnetID, e.st.BlockchainID, proxy.Bytes(), e.st.Validators)
		unsigned, err := pchain.UnsignedConversionMessage(networkID, data)
		if err != nil {
			return err
		}
		// Validators only sign the conversion the P-Chain recorded; catch a mismatch before asking.
		ours, err := message.SubnetToL1ConversionID(data)
		if err != nil {
			return err
		}
		subnet, err := platformvm.NewClient(uri).GetSubnet(ctx, e.st.SubnetID)
		if err != nil {
			return err
		}
		if ours != subnet.ConversionID {
			return fmt.Errorf("conversion ID %s from state/%s.json != P-Chain's %s: validators, order or manager address differ from the convert tx",
				ours, *network, subnet.ConversionID)
		}
		// The L1's own new validators attest the conversion; the justification is the subnet ID.
		// The aggregator refreshes validator sets every 60s, so right after the conversion it may
		// still see none for this subnet. Retry for a few refresh periods.
		var signed []byte
		for start := time.Now(); ; time.Sleep(10 * time.Second) {
			signed, err = l1evm.Aggregate(ctx, e.cfg.SignatureAggregatorURL, unsigned.Bytes(), e.st.SubnetID[:], e.st.SubnetID)
			if err == nil {
				break
			}
			if time.Since(start) > 3*time.Minute {
				return err
			}
			log.Printf("aggregation not ready yet, retrying: %v", err)
		}
		cd := validatormanager.ConversionData{
			SubnetID: e.st.SubnetID, ValidatorManagerBlockchainID: e.st.BlockchainID, ValidatorManagerAddress: proxy,
		}
		for _, v := range e.st.Validators {
			cd.InitialValidators = append(cd.InitialValidators, validatormanager.InitialValidator{
				NodeID: v.NodeID.Bytes(), BlsPublicKey: v.BLSPublicKey, Weight: v.Weight,
			})
		}
		log.Printf("waiting for the L1 epoch to reach P-Chain height %d (the conversion)", e.st.ConvertHeight)
		if err := l1evm.WaitForPChainHeight(ctx, l1, l1uri, e.st.BlockchainID, e.st.ConvertHeight); err != nil {
			return err
		}
		if err := l1evm.InitializeValidatorSet(ctx, l1, proxy, cd, signed); err != nil {
			return err
		}
		e.st.VMInitialized = true
		log.Printf("validator set initialized (%d validators)", len(cd.InitialValidators))
		if err := e.save(); err != nil {
			return err
		}
	}

	if e.st.PoAManager == (common.Address{}) {
		if e.st.PoAManager, err = l1evm.DeployPoAManager(ctx, l1, e.cfg.Owner, proxy); err != nil {
			return err
		}
		log.Printf("PoAManager %s (owner %s) now owns the ValidatorManager", e.st.PoAManager, e.cfg.Owner)
		if err := e.save(); err != nil {
			return err
		}
	}
	return nil
}

// services writes the signature-aggregator and relayer configs to deploy/<network>/
// and makes sure the C-Chain has the Teleporter messenger.
func (e *env) services(ctx context.Context) error {
	if e.st.BlockchainID == ids.Empty {
		return fmt.Errorf("run create first")
	}
	uri, err := e.apiURI(ctx)
	if err != nil {
		return err
	}
	cChainID, err := info.NewClient(uri).GetBlockchainID(ctx, "C")
	if err != nil {
		return err
	}
	cChain, err := e.dial(ctx, l1evm.RPCURL(uri, "C"))
	if err != nil {
		return err
	}
	if err := l1evm.EnsureTeleporter(ctx, cChain); err != nil {
		return err
	}
	if e.cfg.Network == "local" { // tmpnet does not fund the relayer on the C-Chain
		bal, err := cChain.BalanceAt(ctx, e.cfg.RelayerAddress, nil)
		if err != nil {
			return err
		}
		if bal.Sign() == 0 {
			hundred := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
			if _, err := cChain.Send(ctx, &e.cfg.RelayerAddress, hundred, nil, 21_000, nil); err != nil {
				return fmt.Errorf("fund relayer on C-Chain: %w", err)
			}
		}
	}

	dir := filepath.Join("deploy", *network)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	local := e.cfg.Network == "local"
	api := map[string]string{"base-url": uri}
	aggURL, err := url.Parse(e.cfg.SignatureAggregatorURL)
	if err != nil || aggURL.Port() == "" {
		return fmt.Errorf("signatureAggregatorUrl %q needs an explicit port", e.cfg.SignatureAggregatorURL)
	}
	aggPort, _ := strconv.Atoi(aggURL.Port())
	if err := writeJSON(filepath.Join(dir, "signature-aggregator.json"), map[string]any{
		"log-level": "info", "info-api": api, "p-chain-api": api,
		"api-port": aggPort, "metrics-port": aggPort + 1,
		"tracked-subnet-ids": []string{e.st.SubnetID.String()},
		"allow-private-ips":  local,
	}); err != nil {
		return err
	}

	signer, err := relayerSigner(e.cfg.RelayerAddress)
	if err != nil {
		return err
	}
	l1uri, err := e.l1URI(ctx)
	if err != nil {
		return err
	}
	type chain struct {
		subnet, id  ids.ID
		node, alias string
	}
	chains := []chain{
		{e.st.SubnetID, e.st.BlockchainID, l1uri, e.st.BlockchainID.String()},
		{constants.PrimaryNetworkID, cChainID, uri, "C"},
	}
	var srcs, dsts []map[string]any
	for _, c := range chains {
		rpc := l1evm.RPCURL(c.node, c.alias)
		srcs = append(srcs, map[string]any{
			"subnet-id": c.subnet.String(), "blockchain-id": c.id.String(),
			"rpc-endpoint": map[string]string{"base-url": rpc},
			"ws-endpoint":  map[string]string{"base-url": strings.Replace(strings.TrimSuffix(rpc, "/rpc")+"/ws", "http", "ws", 1)},
			"message-contracts": map[string]any{l1evm.Teleporter.Hex(): map[string]any{
				"message-format": "teleporter",
				"settings":       map[string]string{"reward-address": e.cfg.RelayerAddress.Hex()},
			}},
		})
		dst := map[string]any{
			"subnet-id": c.subnet.String(), "blockchain-id": c.id.String(),
			"rpc-endpoint": map[string]string{"base-url": rpc},
		}
		for k, v := range signer {
			dst[k] = v
		}
		dsts = append(dsts, dst)
	}
	relayerPath := filepath.Join(dir, "relayer.json")
	if err := writeJSON(relayerPath, map[string]any{
		"log-level": "info", "info-api": api, "p-chain-api": api,
		"storage-location": filepath.Join(dir, "relayer-storage"),
		"api-port":         relayerAPIPort, "metrics-port": relayerMetricsPort,
		"process-missed-blocks": true,
		"allow-private-ips":     local,
		"source-blockchains":    srcs, "destination-blockchains": dsts,
	}); err != nil {
		return err
	}
	if err := writeChains(filepath.Join(dir, "chains.json"), map[string][2]string{
		"l1":     {l1evm.RPCURL(l1uri, e.st.BlockchainID.String()), e.st.BlockchainID.String()},
		"cchain": {l1evm.RPCURL(uri, "C"), cChainID.String()},
	}); err != nil {
		return err
	}
	log.Printf("wrote %s/{signature-aggregator,relayer,chains}.json\n  ./bin/signature-aggregator --config-file %s/signature-aggregator.json\n  ./bin/icm-relayer --config-file %s",
		dir, dir, relayerPath)
	log.Printf("relayer %s must hold gas on both chains (C-Chain id %s)", e.cfg.RelayerAddress, cChainID)
	return nil
}

func (e *env) msg(ctx context.Context) error {
	uri, err := e.apiURI(ctx)
	if err != nil {
		return err
	}
	cChainID, err := info.NewClient(uri).GetBlockchainID(ctx, "C")
	if err != nil {
		return err
	}
	l1, _, err := e.dialL1(ctx)
	if err != nil {
		return err
	}
	c, err := e.dial(ctx, l1evm.RPCURL(uri, "C"))
	if err != nil {
		return err
	}
	if err := l1evm.WaitForPChainHeight(ctx, c, uri, cChainID, e.st.ConvertHeight); err != nil {
		return err
	}
	for _, leg := range []struct {
		name     string
		src, dst *l1evm.Chain
		dstID    ids.ID
	}{{"L1 -> C-Chain", l1, c, cChainID}, {"C-Chain -> L1", c, l1, e.st.BlockchainID}} {
		id, err := l1evm.SendMessage(ctx, leg.src, leg.dstID, leg.src.Addr, []byte("ping "+time.Now().Format(time.RFC3339)))
		if err != nil {
			return fmt.Errorf("%s: %w", leg.name, err)
		}
		wctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err = l1evm.WaitDelivered(wctx, leg.dst, id)
		cancel()
		if err != nil {
			return fmt.Errorf("%s: %w (is the relayer running?)", leg.name, err)
		}
		log.Printf("%s: message %x delivered", leg.name, id)
	}
	return nil
}

func (e *env) status(ctx context.Context) error {
	b, _ := json.MarshalIndent(e.st, "", "  ")
	fmt.Println(string(b))
	if e.st.ConvertTxID == ids.Empty {
		return nil
	}
	uri, err := e.apiURI(ctx)
	if err != nil {
		return err
	}
	p := platformvm.NewClient(uri)
	for i := range e.st.Validators {
		// Initial validators' validation IDs are subnetID.Append(index in the conversion).
		v, _, err := p.GetL1Validator(ctx, e.st.SubnetID.Append(uint32(i)))
		if err != nil {
			return err
		}
		fmt.Printf("validator %s weight %d balance %.4f AVAX\n", v.NodeID, v.Weight, float64(v.Balance)/float64(units.Avax))
	}
	return nil
}

func (e *env) dialL1(ctx context.Context) (*l1evm.Chain, string, error) {
	uri, err := e.l1URI(ctx)
	if err != nil {
		return nil, "", err
	}
	c, err := e.dial(ctx, l1evm.RPCURL(uri, e.st.BlockchainID.String()))
	return c, uri, err
}

func (e *env) dial(ctx context.Context, url string) (*l1evm.Chain, error) {
	key, err := roleKey("EVM_KEY", avagogenesis.EWOQKey)
	if err != nil {
		return nil, err
	}
	return l1evm.Dial(ctx, url, key.ToECDSA())
}

func pchainKey() (*secp256k1.PrivateKey, error) { return roleKey("PCHAIN_KEY", avagogenesis.EWOQKey) }

// localRelayerKey is the public Hardhat test key (0xf39F…2266), funded in the local L1 genesis and by
// `services` on the local C-Chain. Not tmpnet.HardhatKey: despite its name that holds the EWOQ key,
// which is also the deployer, and the relayer must not share the deployer's nonces.
var localRelayerKey = func() *secp256k1.PrivateKey {
	k, err := secp256k1.ToPrivateKey(common.FromHex("0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"))
	if err != nil {
		panic(err)
	}
	return k
}()

// relayerSigner is the destination signing config: an AWS KMS key if RELAYER_KMS_KEY_ID is set,
// else RELAYER_KEY / PRIVATE_KEY (local default: localRelayerKey).
func relayerSigner(want common.Address) (map[string]any, error) {
	if id := os.Getenv("RELAYER_KMS_KEY_ID"); id != "" {
		return map[string]any{"kms-key-id": id, "kms-aws-region": os.Getenv("RELAYER_KMS_REGION")}, nil
	}
	key, err := roleKey("RELAYER_KEY", localRelayerKey)
	if err != nil {
		return nil, err
	}
	if addr := crypto.PubkeyToAddress(key.ToECDSA().PublicKey); addr != want {
		return nil, fmt.Errorf("relayer key controls %s but config relayerAddress is %s", addr, want)
	}
	return map[string]any{"account-private-key": "0x" + hex.EncodeToString(key.Bytes())}, nil
}

// roleKey reads the role's own variable, else PRIVATE_KEY (one account for every role), else
// on local only the given test key. Accepts hex (0x optional) or PrivateKey-<cb58>.
// PRIVATE_KEY is ignored on local: a fresh tmpnet network only funds the test keys.
func roleKey(name string, localDefault *secp256k1.PrivateKey) (*secp256k1.PrivateKey, error) {
	v, from := os.Getenv(name), name
	if v == "" && *network != "local" {
		v, from = os.Getenv("PRIVATE_KEY"), "PRIVATE_KEY"
	}
	if v == "" {
		if *network != "local" {
			return nil, fmt.Errorf("set PRIVATE_KEY (or %s) in .env for %s", name, *network)
		}
		return localDefault, nil
	}
	key := new(secp256k1.PrivateKey)
	if strings.HasPrefix(v, "PrivateKey-") {
		if err := key.UnmarshalText([]byte(`"` + v + `"`)); err != nil {
			return nil, fmt.Errorf("%s: %w", from, err)
		}
		return key, nil
	}
	b, err := hex.DecodeString(strings.TrimPrefix(v, "0x"))
	if err != nil {
		return nil, fmt.Errorf("%s: not hex or PrivateKey-...", from) // never echo the value
	}
	if key, err = secp256k1.ToPrivateKey(b); err != nil {
		return nil, fmt.Errorf("%s: %w", from, err)
	}
	return key, nil
}

// loadDotEnv sets KEY=VALUE lines from .env (repo root) that aren't already in the environment.
// ponytail: no export/multiline/escape support; add a dotenv library if .env grows past plain keys.
func loadDotEnv() error {
	b, err := os.ReadFile(".env")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	return nil
}

// account prints the addresses PRIVATE_KEY controls on this network, to fund and to put in config.
func (e *env) account() error {
	key, err := pchainKey()
	if err != nil {
		return err
	}
	hrp := constants.GetHRP(constants.LocalID)
	if e.cfg.Network == "fuji" {
		hrp = constants.GetHRP(constants.FujiID)
	}
	p, err := address.Format("P", hrp, key.Address().Bytes())
	if err != nil {
		return err
	}
	evmAddr := crypto.PubkeyToAddress(key.ToECDSA().PublicKey)
	fmt.Printf("P-Chain  %s   fund: validators x %.3f AVAX + fees\n", p, float64(e.cfg.ValidatorBalance)/float64(units.Avax))
	fmt.Printf("EVM      %s   fund on C-Chain (Teleporter/relayer gas); set as owner, relayerAddress and alloc in config/%s.json\n", evmAddr, *network)
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600) // may hold a relayer key
}

// writeChains writes the hand-off file the icm and ictt tools read: name -> {rpc, blockchainID, registry,
// messenger}. Those tools fill registry and messenger; they are kept while the chain's blockchainID is the same.
func writeChains(path string, chains map[string][2]string) error {
	old := map[string]map[string]string{}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &old); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	out := map[string]map[string]string{}
	for name, c := range chains {
		entry := map[string]string{"rpc": c[0], "blockchainID": c[1], "registry": "", "messenger": ""}
		if o := old[name]; o["blockchainID"] == c[1] {
			entry["registry"], entry["messenger"] = o["registry"], o["messenger"]
		}
		out[name] = entry
	}
	return writeJSON(path, out)
}
