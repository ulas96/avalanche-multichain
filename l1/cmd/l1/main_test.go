package main

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/ava-labs/libevm/crypto"
)

// .env's PRIVATE_KEY drives every role on Fuji, is ignored on local, and a role variable overrides it.
func TestDotEnvKeys(t *testing.T) {
	t.Chdir(t.TempDir())
	const hardhat = "0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80" // public test key
	os.WriteFile(".env", []byte("# comment\nPRIVATE_KEY=\""+hardhat+"\"\n"), 0o600)
	os.Unsetenv("PRIVATE_KEY")
	for _, k := range []string{"PCHAIN_KEY", "EVM_KEY", "RELAYER_KEY"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Cleanup(func() { os.Unsetenv("PRIVATE_KEY") })
	if err := loadDotEnv(); err != nil {
		t.Fatal(err)
	}

	*network = "fuji"
	defer func() { *network = "local" }()
	k, err := roleKey("EVM_KEY", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := crypto.PubkeyToAddress(k.ToECDSA().PublicKey).Hex(); got != "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266" {
		t.Fatalf("PRIVATE_KEY -> %s", got)
	}

	*network = "local"
	if k, _ := roleKey("EVM_KEY", nil); k != nil {
		t.Fatal("PRIVATE_KEY must be ignored on local")
	}
}

// Rerunning services keeps the registry/messenger icm deployed, unless the chain itself changed.
func TestWriteChainsKeepsDeployments(t *testing.T) {
	p := t.TempDir() + "/chains.json"
	if err := writeChains(p, map[string][2]string{"l1": {"http://a/rpc", "id1"}, "cchain": {"http://c/rpc", "C1"}}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p, []byte(`{"l1":{"blockchainID":"id1","registry":"0xR","messenger":"0xM"},"cchain":{"blockchainID":"C1","registry":"0xR2"}}`), 0o600)
	if err := writeChains(p, map[string][2]string{"l1": {"http://b/rpc", "id1"}, "cchain": {"http://c/rpc", "C2"}}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	var got map[string]map[string]string
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got["l1"]["registry"] != "0xR" || got["l1"]["messenger"] != "0xM" || got["l1"]["rpc"] != "http://b/rpc" {
		t.Fatalf("l1 = %v, want deployments kept and rpc updated", got["l1"])
	}
	if got["cchain"]["registry"] != "" {
		t.Fatalf("cchain = %v, want deployments reset for a new blockchainID", got["cchain"])
	}
}
