// Command ictt runs the ICTT End-to-End Action List: an ERC20 on the C-Chain
// (ERC20TokenHome) becomes the native gas token of an L1 (NativeTokenRemote).
//
// Usage: set -a; source .env; set +a; go run . <command>
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/ava-labs/libevm/common"
)

// Addresses that are the same on every chain with ICM.
var (
	teleporterAddr = common.HexToAddress("0x253b2784c75e510dD0fF1da844684a1aC0aa5fcf")
	warpAddr       = common.HexToAddress("0x0200000000000000000000000000000000000005")
	nativeMinter   = common.HexToAddress("0x0200000000000000000000000000000000000001")
)

// STATE keeps each network's deployments apart (the root Makefile uses ictt-state.<network>.json).
var stateFile = env("STATE", "ictt-state.json")

// chainsFile is the hand-off `l1 services` writes (l1/deploy/<network>/chains.json), pointed to by CHAINS.
// It supplies defaults for HOME_RPC, REMOTE_RPC, HOME_REGISTRY and REMOTE_REGISTRY; set env vars win.
var chainsFile = func() map[string]map[string]string {
	m := map[string]map[string]string{}
	if p := os.Getenv("CHAINS"); p != "" {
		b, err := os.ReadFile(p)
		must(err)
		must(json.Unmarshal(b, &m))
	}
	return m
}()

// fromChains returns chainsFile[chain][field], or def when it is empty.
func fromChains(chain, field, def string) string {
	if v := chainsFile[chain][field]; v != "" {
		return v
	}
	return def
}

// state holds what the tool deployed, so every step can be rerun and resumed.
type state struct {
	Token          common.Address `json:"token"`
	HomeTT         common.Address `json:"homeTokenTransferrer"`
	RemoteTT       common.Address `json:"remoteTokenTransferrer"`
	RemoteRegistry common.Address `json:"remoteRegistry"`
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func mustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Fatalf("%s is not set (see .env.example)", k)
	}
	return v
}

// envAddr returns the env address if set, else the one from state.
func envAddr(k string, fallback common.Address) common.Address {
	v := os.Getenv(k)
	if v == "" {
		return fallback
	}
	if !common.IsHexAddress(v) {
		log.Fatalf("%s=%q is not an address", k, v)
	}
	return common.HexToAddress(v)
}

func loadState() *state {
	s := &state{}
	b, err := os.ReadFile(stateFile)
	if errors.Is(err, os.ErrNotExist) {
		return s
	}
	must(err)
	must(json.Unmarshal(b, s))
	return s
}

func (s *state) save() {
	b, err := json.MarshalIndent(s, "", "  ")
	must(err)
	must(os.WriteFile(stateFile, append(b, '\n'), 0o644))
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func assert(ok bool, format string, a ...any) {
	if !ok {
		log.Fatalf("CHECK FAILED: "+format, a...)
	}
	fmt.Printf("  ok  "+format+"\n", a...)
}

var commands = []struct {
	name, help string
	run        func(*app)
}{
	{"check", "Step 1: verify ICM, registries, blockchain IDs and minter rights on both chains", (*app).check},
	{"setup-l1-icm", "Step 1: deploy TeleporterMessenger v1.0.0 and a TeleporterRegistry on the L1 if missing", (*app).setupL1ICM},
	{"deploy-test-token", "optional: deploy a test 18-decimal ERC20 on the home chain (mints 1e10 to you)", (*app).deployTestToken},
	{"deploy-home", "Step 2: deploy ERC20TokenHome on the home chain", (*app).deployHome},
	{"deploy-remote", "Step 3: deploy NativeTokenRemote on the L1 and grant it native-minter rights", (*app).deployRemote},
	{"register", "Step 4: register the remote with the home and wait for delivery", (*app).register},
	{"collateral", "Step 5: add the collateral the home needs for the remote", (*app).collateral},
	{"send", "Step 6: send AMOUNT tokens home -> L1 and wait until they land as native coin", (*app).send},
	{"send-back", "Step 6: send AMOUNT native coin L1 -> home and wait until the ERC20 lands", (*app).sendBack},
	{"report-fees", "Step 8: report burned L1 tx fees to the home", (*app).reportFees},
	{"all", "deploy-home, deploy-remote, register, collateral, send, send-back (after check, with the l1 relayer running)", (*app).all},
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: go run . <command>\n\ncommands:")
	for _, c := range commands {
		fmt.Fprintf(os.Stderr, "  %-18s %s\n", c.name, c.help)
	}
	os.Exit(2)
}

func main() {
	log.SetFlags(0)
	if len(os.Args) != 2 {
		usage()
	}
	name := strings.TrimSpace(os.Args[1])
	for _, c := range commands {
		if c.name == name {
			c.run(newApp())
			return
		}
	}
	usage()
}
