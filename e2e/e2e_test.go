//go:build e2e

// End-to-end test of the whole stack, driven through the same commands participants run:
// the L1 (l1/bin/l1), the signature aggregator, the ICM relayer, the ICM messaging app (bin/icm)
// and the ICTT bridge (bin/ictt). Each service is its own subtest, so a failure names the service.
// Besides the CLIs it hits every endpoint a participant integrates with over plain HTTP/JSON-RPC
// (stdlib only), so the helpers at the bottom double as examples of the wire API.
//
//	make e2e        local tmpnet: launches everything, then tears it down
//	make e2e-check  the local stack `make up` left running; leaves it running
//	make e2e-fuji   an L1 already launched on Fuji, with its relayer running
package e2e

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// EWOQ: tmpnet's pre-funded key, owner and native-minter admin of the local L1. Never use it elsewhere.
const ewoq = "0x56289e99c94b6912bfc12adc093c9b51124f0dc54ac7a766b2bc5ccf558d8027"

// Same address on every chain with ICM.
const (
	teleporter = "0x253b2784c75e510dD0fF1da844684a1aC0aa5fcf"
	warp       = "0x0200000000000000000000000000000000000005"
	vmProxy    = "0xfacade0000000000000000000000000000000000" // ValidatorManager proxy, in the L1 genesis
)

type stack struct {
	top        *testing.T // processes and the network live as long as the top-level test
	root       string
	net        string
	env        []string
	relayerURL string
}

// l1State is the part of l1/state/<network>.json the test reads.
type l1State struct {
	SubnetID     string `json:"subnetId"`
	BlockchainID string `json:"blockchainId"`
	PoAManager   string `json:"poaManager"`
	Validators   []struct {
		NodeID string `json:"nodeId"`
		Weight uint64 `json:"weight"`
	} `json:"validators"`
	VMInitialized bool `json:"validatorSetInitialized"`
}

// l1Config is the part of l1/config/<network>.json the test reads.
type l1Config struct {
	ChainID       uint64 `json:"evmChainId"`
	Owner         string `json:"owner"`
	AggregatorURL string `json:"signatureAggregatorUrl"`
}

// chain is one entry of the hand-off file l1/deploy/<network>/chains.json.
type chain struct {
	RPC          string `json:"rpc"`
	BlockchainID string `json:"blockchainID"`
	Registry     string `json:"registry"`
	Messenger    string `json:"messenger"`
}

func newStack(t *testing.T, network string) *stack {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	for _, bin := range []string{"l1/bin/l1", "bin/icm", "bin/ictt"} {
		if _, err := os.Stat(filepath.Join(root, bin)); err != nil {
			t.Fatalf("%s missing: run `make bins` first", bin)
		}
	}
	return &stack{top: t, root: root, net: network, relayerURL: "http://127.0.0.1:8085", env: append(os.Environ(),
		"CHAINS="+filepath.Join(root, "l1/deploy", network, "chains.json"),
		"STATE="+filepath.Join(root, "ictt", "ictt-state."+network+".json"),
	)}
}

// localStack uses the local test keys; later entries win over the caller's environment (e.g. a Fuji .env).
func localStack(t *testing.T) *stack {
	s := newStack(t, "local")
	s.env = append(s.env,
		"PRIVATE_KEY="+ewoq, "MINTER_ADMIN_KEY="+ewoq, "MANAGER=", "TOKEN=",
		"HOME_RPC=", "REMOTE_RPC=", "HOME_REGISTRY=", "REMOTE_REGISTRY=",
		"NATIVE_SYMBOL=TOK", "AMOUNT=10",
		// ponytail: the L1's genesis native supply, sum of l1/config/local.json alloc; change them together.
		"INITIAL_RESERVE_IMBALANCE=1001000",
	)
	return s
}

func TestLocal(t *testing.T) {
	s := localStack(t)
	// A fresh network needs a fresh genesis and fresh ICTT deployments.
	os.Remove(filepath.Join(s.root, "l1/genesis/local.json"))
	os.Remove(filepath.Join(s.root, "ictt/ictt-state.local.json"))

	var relayer *exec.Cmd
	s.step("L1", func(t *testing.T) {
		s.l1(t, "genesis")
		s.l1(t, "local-up")
		s.top.Cleanup(func() { s.cmd("l1/bin/l1", "local-down").Run() })
		s.l1(t, "create")
		s.l1(t, "services")
		s.start(t, "l1/bin/signature-aggregator", "--config-file", "deploy/local/signature-aggregator.json")
		s.l1(t, "-yes", "convert") // the aggregator signs the conversion
		s.l1(t, "init-vm")
		s.checkL1(t)
	})
	s.step("Chains", s.checkChains)
	s.step("Relayer", func(t *testing.T) {
		relayer = s.start(t, "l1/bin/icm-relayer", "--config-file", "deploy/local/relayer.json")
		s.checkRelayer(t)
	})
	s.step("SignatureAggregator", s.checkAggregator)
	s.apps(t, true)
	s.step("Rerun", s.rerun)
	s.step("RelayerRecovery", func(t *testing.T) {
		// A message sent while the relayer is down is delivered after it restarts (process-missed-blocks).
		stop(relayer)
		send := s.cmd("bin/icm", "send", "-chains", s.chains(), "-from", "l1", "-to", "cchain", "sent while relayer down "+stamp())
		if err := send.Start(); err != nil {
			t.Fatal(err)
		}
		// ponytail: fixed pause so the send is mined before the restart; the relayer recovers either way.
		time.Sleep(10 * time.Second)
		s.start(t, "l1/bin/icm-relayer", "--config-file", "deploy/local/relayer.json")
		if err := send.Wait(); err != nil {
			t.Fatalf("message sent while the relayer was down was not delivered: %v", err)
		}
	})
}

// TestRunning checks the local stack `make up` left running, and leaves it running.
func TestRunning(t *testing.T) {
	s := localStack(t)
	var st l1State
	if readJSON(filepath.Join(s.root, "l1/state/local.json"), &st) != nil || !st.VMInitialized {
		t.Skip("no local L1: run `make up` first")
	}
	if resp, err := http.Get(s.relayerURL + "/health"); err != nil {
		t.Skipf("relayer not answering (%v): run `make up` first", err)
	} else {
		resp.Body.Close()
	}
	s.step("L1", s.checkL1)
	s.step("Chains", s.checkChains)
	s.step("Relayer", s.checkRelayer)
	s.step("SignatureAggregator", s.checkAggregator)
	s.apps(t, true)
	s.step("Rerun", s.rerun)
	s.summary()
}

func TestFuji(t *testing.T) {
	root, _ := filepath.Abs("..")
	var st l1State
	if readJSON(filepath.Join(root, "l1/state/fuji.json"), &st) != nil || !st.VMInitialized {
		t.Skip("no launched Fuji L1: run the l1 Fuji steps (l1/README.md) first")
	}
	for _, k := range []string{"PRIVATE_KEY", "NATIVE_SYMBOL", "INITIAL_RESERVE_IMBALANCE"} {
		if os.Getenv(k) == "" {
			t.Skipf("%s is not set (see .env.example)", k)
		}
	}
	s := newStack(t, "fuji")
	if u := os.Getenv("RELAYER_URL"); u != "" {
		s.relayerURL = u
	}
	s.step("L1", s.checkL1)
	s.step("Chains", s.checkChains)
	s.step("Relayer", s.checkRelayer)
	s.step("SignatureAggregator", s.checkAggregator)
	s.apps(t, os.Getenv("TOKEN") == "")
	s.step("Rerun", s.rerun)
	s.summary()
}

// checkL1: the P-Chain lists the L1's validators with their weight, and the PoA ownership chain is
// ValidatorManager proxy -> PoAManager -> config owner.
func (s *stack) checkL1(t *testing.T) {
	s.l1(t, "status")
	st, cfg, chains := s.state(t), s.config(t), s.chainsFile(t)

	var vs struct {
		Validators []struct {
			NodeID string      `json:"nodeID"`
			Weight json.Number `json:"weight"`
		} `json:"validators"`
	}
	rpc(t, node(chains["cchain"].RPC)+"/ext/bc/P", "platform.getCurrentValidators", map[string]any{"subnetID": st.SubnetID}, &vs)
	if len(vs.Validators) != len(st.Validators) {
		t.Fatalf("P-Chain lists %d validators for subnet %s, state has %d", len(vs.Validators), st.SubnetID, len(st.Validators))
	}
	weights := map[string]string{}
	for _, v := range vs.Validators {
		weights[v.NodeID] = v.Weight.String()
	}
	for _, v := range st.Validators {
		if got := weights[v.NodeID]; got != fmt.Sprint(v.Weight) {
			t.Fatalf("validator %s: P-Chain weight %q, want %d", v.NodeID, got, v.Weight)
		}
	}

	l1 := chains["l1"].RPC
	if got := owner(t, l1, vmProxy); !strings.EqualFold(got, st.PoAManager) {
		t.Fatalf("ValidatorManager %s owner %s, want PoAManager %s", vmProxy, got, st.PoAManager)
	}
	if got := owner(t, l1, st.PoAManager); !strings.EqualFold(got, cfg.Owner) {
		t.Fatalf("PoAManager %s owner %s, want config owner %s", st.PoAManager, got, cfg.Owner)
	}
	t.Logf("%d validators active, ValidatorManager %s -> PoAManager %s -> owner %s", len(st.Validators), vmProxy, st.PoAManager, cfg.Owner)
}

// checkChains probes each chain in chains.json the way a dapp or backend would.
func (s *stack) checkChains(t *testing.T) {
	cfg := s.config(t)
	for name, c := range s.chainsFile(t) {
		var id string
		rpc(t, c.RPC, "eth_chainId", []any{}, &id)
		if name == "l1" && id != fmt.Sprintf("0x%x", cfg.ChainID) {
			t.Fatalf("l1 eth_chainId %s, want evmChainId %d", id, cfg.ChainID)
		}
		var boot struct{ IsBootstrapped bool }
		rpc(t, node(c.RPC)+"/ext/info", "info.isBootstrapped", map[string]string{"chain": c.BlockchainID}, &boot)
		if !boot.IsBootstrapped {
			t.Fatalf("%s: node %s has not bootstrapped chain %s", name, node(c.RPC), c.BlockchainID)
		}
		if s.net == "local" { // public Fuji API nodes may not expose /ext/health
			healthy(t, node(c.RPC)+"/ext/health")
		}
		upgradesToWS(t, strings.TrimSuffix(c.RPC, "/rpc")+"/ws")
		hasCode(t, c.RPC, teleporter, name+" TeleporterMessenger")
		if bcID := ethCall(t, c.RPC, warp, "0x4213cf78"); strings.Trim(strings.TrimPrefix(bcID, "0x"), "0") == "" { // getBlockchainID()
			t.Fatalf("%s: Warp precompile getBlockchainID() = %s (is Warp enabled?)", name, bcID)
		}
		t.Logf("%s: chain id %s, rpc %s, ws ok, Teleporter and Warp present", name, id, c.RPC)
	}
}

// checkRelayer: health, metrics (local), and a raw Teleporter message each way.
func (s *stack) checkRelayer(t *testing.T) {
	healthy(t, s.relayerURL+"/health")
	if s.net == "local" {
		var rc struct {
			Metrics int `json:"metrics-port"`
		}
		must(t, readJSON(filepath.Join(s.root, "l1/deploy/local/relayer.json"), &rc))
		healthy(t, fmt.Sprintf("http://127.0.0.1:%d/metrics", rc.Metrics))
	}
	s.l1(t, "msg") // raw Teleporter, L1 -> C-Chain and back, waits for MessageReceived
}

// checkAggregator signs the latest Warp message the L1 emitted (left by `l1 msg`) through
// POST /aggregate-signatures, the call a participant's own relaying or validator-manager code makes.
func (s *stack) checkAggregator(t *testing.T) {
	url := s.config(t).AggregatorURL
	if u := os.Getenv("AGGREGATOR_URL"); u != "" {
		url = u
	}
	url = strings.TrimRight(url, "/")
	if s.net == "local" {
		healthy(t, url+"/health")
		var ac struct {
			Metrics int `json:"metrics-port"`
		}
		must(t, readJSON(filepath.Join(s.root, "l1/deploy/local/signature-aggregator.json"), &ac))
		healthy(t, fmt.Sprintf("http://127.0.0.1:%d/metrics", ac.Metrics))
	} else if resp, err := http.Get(url + "/health"); err != nil || resp.StatusCode != http.StatusOK {
		t.Skipf("signature aggregator %s not running (on Fuji it is only needed for convert/init-vm; set AGGREGATOR_URL)", url)
	}

	var logs []struct {
		Data string `json:"data"`
	}
	rpc(t, s.chainsFile(t)["l1"].RPC, "eth_getLogs", []any{map[string]string{"address": warp, "fromBlock": "0x0", "toBlock": "latest"}}, &logs)
	if len(logs) == 0 {
		t.Fatal("no SendWarpMessage log on the L1 (the Relayer step's `l1 msg` should have left one)")
	}
	// SendWarpMessage(address indexed, bytes32 indexed, bytes message): data is abi.encode(bytes).
	data, err := hex.DecodeString(strings.TrimPrefix(logs[len(logs)-1].Data, "0x"))
	must(t, err)
	if len(data) < 64 {
		t.Fatalf("short SendWarpMessage data: %x", data)
	}
	n := new(big.Int).SetBytes(data[32:64]).Int64()
	if int64(len(data)) < 64+n {
		t.Fatalf("SendWarpMessage data shorter than its length %d", n)
	}
	unsigned := data[64 : 64+n]

	body, _ := json.Marshal(map[string]any{
		"message":           hex.EncodeToString(unsigned),
		"signing-subnet-id": s.state(t).SubnetID,
		"quorum-percentage": 67,
	})
	resp, err := http.Post(url+"/aggregate-signatures", "application/json", bytes.NewReader(body))
	must(t, err)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Signed string `json:"signed-message"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil {
		t.Fatalf("POST %s/aggregate-signatures: %s %s", url, resp.Status, raw)
	}
	signed, err := hex.DecodeString(strings.TrimPrefix(out.Signed, "0x"))
	if err != nil || len(signed) <= len(unsigned) || !bytes.HasPrefix(signed, unsigned) {
		t.Fatalf("signed-message %q is not the unsigned message plus a signature", out.Signed)
	}
	t.Logf("aggregator signed a %d-byte L1 Warp message (%d signature bytes)", len(unsigned), len(signed)-len(unsigned))
}

// apps runs the ICM messaging app and the ICTT bridge against the running L1 and relayer.
func (s *stack) apps(t *testing.T, testToken bool) {
	s.step("ICM", func(t *testing.T) {
		chains := s.chains()
		s.run(t, "bin/icm", "deploy", "-chains", chains) // registry + TestMessenger on both chains
		for name, c := range s.chainsFile(t) {
			hasCode(t, c.RPC, c.Registry, name+" TeleporterRegistry")
			hasCode(t, c.RPC, c.Messenger, name+" TestMessenger")
		}
		toL1, toC := "hello L1 "+stamp(), "hello C-Chain "+stamp()
		s.run(t, "bin/icm", "send", "-chains", chains, "-from", "cchain", "-to", "l1", toL1)
		s.run(t, "bin/icm", "send", "-chains", chains, "-from", "l1", "-to", "cchain", toC)
		if out := s.out(t, "bin/icm", "read", "-chains", chains, "-on", "l1", "-from", "cchain"); !strings.Contains(out, toL1) {
			t.Fatalf("icm read on l1 does not show %q", toL1)
		}
		if out := s.out(t, "bin/icm", "read", "-chains", chains, "-on", "cchain", "-from", "l1"); !strings.Contains(out, toC) {
			t.Fatalf("icm read on cchain does not show %q", toC)
		}
	})
	s.step("ICTT", func(t *testing.T) {
		if testToken {
			s.run(t, "bin/ictt", "deploy-test-token")
		}
		// Each command asserts its own result: registration seen on the home, collateralized,
		// native coin minted on the L1, ERC20 back on the C-Chain.
		for _, c := range []string{"check", "deploy-home", "deploy-remote", "register", "collateral", "send", "send-back", "report-fees"} {
			s.run(t, "bin/ictt", c)
		}
		st, chains := s.ictt(t), s.chainsFile(t)
		token := st["token"]
		if strings.Trim(strings.TrimPrefix(token, "0x"), "0") == "" {
			token = os.Getenv("TOKEN")
		}
		hasCode(t, chains["cchain"].RPC, token, "ERC20 token")
		hasCode(t, chains["cchain"].RPC, st["homeTokenTransferrer"], "ERC20TokenHome")
		hasCode(t, chains["l1"].RPC, st["remoteTokenTransferrer"], "NativeTokenRemote")
	})
}

// rerun: every step a participant may run twice is idempotent, and a second ICTT round trip works.
func (s *stack) rerun(t *testing.T) {
	if s.net == "local" {
		for _, args := range [][]string{{"create"}, {"services"}, {"-yes", "convert"}, {"init-vm"}} {
			s.l1(t, args...)
		}
	}
	s.run(t, "bin/icm", "deploy", "-chains", s.chains())
	s.run(t, "bin/ictt", "all")
}

// summary prints the endpoints and addresses to plug into your own app.
func (s *stack) summary() {
	var b strings.Builder
	fmt.Fprintf(&b, "\n=== integration summary (%s) ===\nrelayer:    %s\n", s.net, s.relayerURL)
	var cfg l1Config
	if readJSON(filepath.Join(s.root, "l1/config", s.net+".json"), &cfg) == nil {
		fmt.Fprintf(&b, "aggregator: %s\n", cfg.AggregatorURL)
	}
	for _, f := range []string{filepath.Join("l1/deploy", s.net, "chains.json"), filepath.Join("ictt", "ictt-state."+s.net+".json")} {
		if raw, err := os.ReadFile(filepath.Join(s.root, f)); err == nil {
			fmt.Fprintf(&b, "%s:\n%s", f, raw)
		}
	}
	s.top.Log(b.String())
}

func (s *stack) step(name string, f func(*testing.T)) {
	if !s.top.Run(name, f) {
		s.top.FailNow() // later services depend on this one
	}
}

func (s *stack) chains() string { return filepath.Join(s.root, "l1/deploy", s.net, "chains.json") }

func (s *stack) chainsFile(t *testing.T) map[string]chain {
	t.Helper()
	m := map[string]chain{}
	must(t, readJSON(s.chains(), &m))
	for _, name := range []string{"l1", "cchain"} {
		if m[name].RPC == "" {
			t.Fatalf("%s has no %s.rpc (run `l1 services`)", s.chains(), name)
		}
	}
	return m
}

func (s *stack) state(t *testing.T) l1State {
	t.Helper()
	var st l1State
	must(t, readJSON(filepath.Join(s.root, "l1/state", s.net+".json"), &st))
	return st
}

func (s *stack) config(t *testing.T) l1Config {
	t.Helper()
	var c l1Config
	must(t, readJSON(filepath.Join(s.root, "l1/config", s.net+".json"), &c))
	return c
}

func (s *stack) ictt(t *testing.T) map[string]string {
	t.Helper()
	m := map[string]string{}
	must(t, readJSON(filepath.Join(s.root, "ictt", "ictt-state."+s.net+".json"), &m))
	return m
}

// cmd runs a binary from the root; l1 and its services run inside l1/, which their relative paths expect.
func (s *stack) cmd(bin string, args ...string) *exec.Cmd {
	c := exec.Command(filepath.Join(s.root, bin), args...)
	c.Dir = s.root
	if filepath.Dir(bin) == "l1/bin" {
		c.Dir = filepath.Join(s.root, "l1")
	}
	c.Env = s.env
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c
}

func (s *stack) run(t *testing.T, bin string, args ...string) {
	t.Helper()
	s.out(t, bin, args...)
}

// out runs bin like run, and also returns its stdout.
func (s *stack) out(t *testing.T, bin string, args ...string) string {
	t.Helper()
	var buf bytes.Buffer
	c := s.cmd(bin, args...)
	c.Stdout = io.MultiWriter(os.Stdout, &buf)
	if err := c.Run(); err != nil {
		t.Fatalf("%s %v: %v", filepath.Base(bin), args, err)
	}
	return buf.String()
}

func (s *stack) l1(t *testing.T, args ...string) {
	t.Helper()
	s.run(t, "l1/bin/l1", append([]string{"-network", s.net}, args...)...)
}

// start runs a long-lived service until the top-level test ends; its log goes to l1/deploy/<network>/.
func (s *stack) start(t *testing.T, bin string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := s.cmd(bin, args...)
	log, err := os.OpenFile(filepath.Join(s.root, "l1/deploy", s.net, filepath.Base(bin)+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	s.top.Cleanup(func() { cmd.Process.Kill(); <-exited })
	select { // let it connect to peers; a quick exit means e.g. its port is taken
	case <-exited:
		t.Fatalf("%s exited at start, see %s", bin, log.Name())
	case <-time.After(5 * time.Second):
	}
	return cmd
}

func stop(cmd *exec.Cmd) {
	cmd.Process.Kill()
	for cmd.ProcessState == nil { // reaped by start's goroutine
		time.Sleep(100 * time.Millisecond)
	}
}

// healthy waits up to a minute for url to answer 200.
func healthy(t *testing.T, url string) {
	t.Helper()
	var last string
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(2 * time.Second) {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			last = resp.Status
		} else {
			last = err.Error()
		}
	}
	t.Fatalf("%s not healthy: %s", url, last)
}

// rpc makes a JSON-RPC 2.0 call (EVM, P-Chain and Info APIs all speak it) and decodes the result into out.
func rpc(t *testing.T, url, method string, params, out any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("%s %s: %v", url, method, err)
	}
	defer resp.Body.Close()
	var r struct {
		Result json.RawMessage
		Error  *struct{ Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		t.Fatalf("%s %s: %s: %v", url, method, resp.Status, err)
	}
	if r.Error != nil {
		t.Fatalf("%s %s: %s", url, method, r.Error.Message)
	}
	if err := json.Unmarshal(r.Result, out); err != nil {
		t.Fatalf("%s %s result %s: %v", url, method, r.Result, err)
	}
}

func ethCall(t *testing.T, url, to, data string) string {
	t.Helper()
	var out string
	rpc(t, url, "eth_call", []any{map[string]string{"to": to, "data": data}, "latest"}, &out)
	return out
}

// owner calls owner() (selector 0x8da5cb5b) and returns the address.
func owner(t *testing.T, url, contract string) string {
	t.Helper()
	out := ethCall(t, url, contract, "0x8da5cb5b")
	if len(out) != 66 {
		t.Fatalf("%s owner() = %q", contract, out)
	}
	return "0x" + out[26:]
}

func hasCode(t *testing.T, url, addr, what string) {
	t.Helper()
	if addr == "" {
		t.Fatalf("%s: no address recorded", what)
	}
	var code string
	rpc(t, url, "eth_getCode", []any{addr, "latest"}, &code)
	if code == "" || code == "0x" {
		t.Fatalf("%s %s has no code at %s", what, addr, url)
	}
}

// upgradesToWS checks the node accepts a WebSocket handshake (eth_subscribe clients and the relayer use it).
func upgradesToWS(t *testing.T, url string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil) // the http(s) form of the ws URL
	must(t, err)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("avalanche-e2e-ws")))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("websocket %s: %v", url, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("websocket %s: %s, want 101", url, resp.Status)
	}
}

// node is the node base URL of an RPC URL such as http://host:9650/ext/bc/C/rpc.
func node(rpcURL string) string {
	if i := strings.Index(rpcURL, "/ext/"); i >= 0 {
		return rpcURL[:i]
	}
	return rpcURL
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func stamp() string { return fmt.Sprint(time.Now().UnixNano()) }
