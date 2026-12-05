package main

import (
	"math/big"
	"testing"
)

func TestUnitsAndScale(t *testing.T) {
	six, _ := units("1.5", 6)
	if six.Cmp(big.NewInt(1_500_000)) != 0 {
		t.Fatalf("1.5 @6 = %s", six)
	}
	if _, err := units("0.0000001", 6); err == nil {
		t.Fatal("expected too-many-decimals error")
	}
	if _, err := units("-1", 18); err == nil {
		t.Fatal("expected error for negative amount")
	}
	// 6-decimal home -> 18-decimal native remote: multiplier 1e12, multiply on remote.
	mult := big.NewInt(1e12)
	if got := scale(six, mult, true); got.String() != "1500000000000000000" {
		t.Fatalf("to remote = %s", got)
	}
	if got := scale(scale(six, mult, true), mult, false); got.Cmp(six) != 0 {
		t.Fatalf("round trip = %s", got)
	}
}
