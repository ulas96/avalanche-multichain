//go:build e2e

// End-to-end test of the whole stack, driven through the same commands participants run:
// the L1 (l1/bin/l1), the signature aggregator, the ICM relayer, the ICM messaging app (bin/icm)
// and the ICTT bridge (bin/ictt). Each service is its own subtest, so a failure names the service.
//
//	make e2e        local tmpnet: launches everything, then tears it down
//	make e2e-fuji   an L1 already launched on Fuji, with its relayer running
package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// EWOQ: tmpnet's pre-funded key, owner and native-minter admin of the local L1. Never use it elsewhere.
const ewoq = "0x56289e99c94b6912bfc12adc093c9b51124f0dc54ac7a766b2bc5ccf558d8027"

type stack struct {
	top  *testing.T // processes and the network live as long as the top-level test
	root string
	net  string
	env  []string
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
	return &stack{top: t, root: root, net: network, env: append(os.Environ(),
		"CHAINS="+filepath.Join(root, "l1/deploy", network, "chains.json"),
		"STATE="+filepath.Join(root, "ictt", "ictt-state."+network+".json"),
	)}
}

func TestLocal(t *testing.T) {
	s := newStack(t, "local")
	s.env = append(s.env, // later entries win over the caller's environment (e.g. a Fuji .env)
		"PRIVATE_KEY="+ewoq, "MINTER_ADMIN_KEY="+ewoq, "MANAGER=", "TOKEN=",
		"HOME_RPC=", "REMOTE_RPC=", "HOME_REGISTRY=", "REMOTE_REGISTRY=",
		"NATIVE_SYMBOL=TOK", "AMOUNT=10",
		// ponytail: the L1's genesis native supply, sum of l1/config/local.json alloc; change them together.
		"INITIAL_RESERVE_IMBALANCE=1001000",
	)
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
		s.l1(t, "status")
	})
	s.step("SignatureAggregator", func(t *testing.T) { healthy(t, "http://127.0.0.1:8082/health") })
	s.step("Relayer", func(t *testing.T) {
		relayer = s.start(t, "l1/bin/icm-relayer", "--config-file", "deploy/local/relayer.json")
		healthy(t, "http://127.0.0.1:8085/health")
		s.l1(t, "msg") // raw Teleporter, L1 -> C-Chain and back, waits for MessageReceived
	})
	s.apps(t, true)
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

func TestFuji(t *testing.T) {
	root, _ := filepath.Abs("..")
	var st struct {
		ValidatorSetInitialized bool `json:"validatorSetInitialized"`
	}
	b, err := os.ReadFile(filepath.Join(root, "l1/state/fuji.json"))
	if err != nil || json.Unmarshal(b, &st) != nil || !st.ValidatorSetInitialized {
		t.Skip("no launched Fuji L1: run the l1 Fuji steps (l1/README.md) first")
	}
	for _, k := range []string{"PRIVATE_KEY", "NATIVE_SYMBOL", "INITIAL_RESERVE_IMBALANCE"} {
		if os.Getenv(k) == "" {
			t.Skipf("%s is not set (see .env.example)", k)
		}
	}
	s := newStack(t, "fuji")
	relayerURL := os.Getenv("RELAYER_URL")
	if relayerURL == "" {
		relayerURL = "http://127.0.0.1:8085"
	}
	s.step("L1", func(t *testing.T) { s.l1(t, "status") })
	s.step("Relayer", func(t *testing.T) {
		healthy(t, relayerURL+"/health")
		s.l1(t, "msg")
	})
	s.apps(t, os.Getenv("TOKEN") == "")
}

// apps runs the ICM messaging app and the ICTT bridge against the running L1 and relayer.
func (s *stack) apps(t *testing.T, testToken bool) {
	s.step("ICM", func(t *testing.T) {
		chains := s.chains()
		s.run(t, "bin/icm", "deploy", "-chains", chains) // registry + TestMessenger on both chains
		s.run(t, "bin/icm", "send", "-chains", chains, "-from", "cchain", "-to", "l1", "hello L1 "+stamp())
		s.run(t, "bin/icm", "send", "-chains", chains, "-from", "l1", "-to", "cchain", "hello C-Chain "+stamp())
		s.run(t, "bin/icm", "read", "-chains", chains, "-on", "l1", "-from", "cchain")
		s.run(t, "bin/icm", "read", "-chains", chains, "-on", "cchain", "-from", "l1")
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
	})
}

func (s *stack) step(name string, f func(*testing.T)) {
	if !s.top.Run(name, f) {
		s.top.FailNow() // later services depend on this one
	}
}

func (s *stack) chains() string { return filepath.Join(s.root, "l1/deploy", s.net, "chains.json") }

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
	if err := s.cmd(bin, args...).Run(); err != nil {
		t.Fatalf("%s %v: %v", filepath.Base(bin), args, err)
	}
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

func stamp() string { return fmt.Sprint(time.Now().UnixNano()) }
