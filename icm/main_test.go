package main

import (
	"encoding/hex"
	"testing"
)

func TestChainID(t *testing.T) {
	id, err := Chain{BlockchainID: "yH8D7ThNJkxmtkuv2jgBa4P1Rn3Qpr4pPr7QYNfcdoS6k6HWp"}.ID()
	if err != nil {
		t.Fatal(err)
	}
	// Fuji C-Chain blockchain ID as raw bytes, the form Teleporter uses for destinationBlockchainID.
	const want = "7fc93d85c6d62c5b2ac0b519c87010ea5294012d1e407030d6acd0021cac10d5"
	if got := hex.EncodeToString(id[:]); got != want {
		t.Fatalf("cchain id = %s, want %s", got, want)
	}
}
