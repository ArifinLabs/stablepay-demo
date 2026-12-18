package hdwallet

import (
	"strings"
	"testing"
)

// Public test vectors. These mnemonics are well known; never send real funds
// to anything derived from them.
var vectors = []struct {
	name     string
	mnemonic string
	addrs    map[uint32]string
}{
	{
		// Foundry/Hardhat default dev mnemonic.
		name:     "anvil",
		mnemonic: "test test test test test test test test test test test junk",
		addrs: map[uint32]string{
			0: "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266",
			1: "0x70997970C51812dc3A010C7d01b50e0d17dc79C8",
		},
	},
	{
		// BIP-39 test mnemonic; the demo's .env.example uses its xpub.
		name:     "abandon",
		mnemonic: "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about",
		addrs: map[uint32]string{
			0: "0x9858EfFD232B4033E47d90003D41EC34EcaEda94",
		},
	},
}

func TestDeriveFromMnemonicXpub(t *testing.T) {
	for _, v := range vectors {
		t.Run(v.name, func(t *testing.T) {
			xpub, err := AccountXpubFromMnemonic(v.mnemonic, "")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(xpub, "xpub") {
				t.Fatalf("xpub = %s", xpub)
			}
			w, err := NewEVM(xpub)
			if err != nil {
				t.Fatal(err)
			}
			for i, want := range v.addrs {
				got, err := w.Address(i)
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Errorf("index %d = %s, want %s", i, got, want)
				}
			}
		})
	}
}

func TestDistinctAddresses(t *testing.T) {
	xpub, _ := AccountXpubFromMnemonic(vectors[1].mnemonic, "")
	w, _ := NewEVM(xpub)
	seen := map[string]bool{}
	for i := uint32(0); i < 50; i++ {
		a, err := w.Address(i)
		if err != nil {
			t.Fatal(err)
		}
		if seen[a] {
			t.Fatalf("duplicate address %s at %d", a, i)
		}
		seen[a] = true
	}
}

func TestRejects(t *testing.T) {
	if _, err := NewEVM("not-a-key"); err == nil {
		t.Error("garbage accepted")
	}
	// The BIP-32 test vector 1 master private key: must be refused.
	xprv := "xprv9s21ZrQH143K3QTDL4LXw2F7HEK3wJUD2nW2nRk4stbPy6cq3jPPqjiChkVvvNKmPGJxWUtg6LnF5kejMRNNU3TGtRBeJgk33yuGBxrMPHi"
	if _, err := NewEVM(xprv); err == nil || !strings.Contains(err.Error(), "private") {
		t.Errorf("xprv: err = %v", err)
	}
	// Master-level xpub (depth 0) is the wrong level.
	xpubMaster := "xpub661MyMwAqRbcFtXgS5sYJABqqG9YLmC4Q1Rdap9gSE8NqtwybGhePY2gZ29ESFjqJoCu1Rupje8YtGqsefD265TMg7usUDFdp6W1EGMcet8"
	if _, err := NewEVM(xpubMaster); err == nil || !strings.Contains(err.Error(), "depth") {
		t.Errorf("master xpub: err = %v", err)
	}
	xpub, _ := AccountXpubFromMnemonic(vectors[1].mnemonic, "")
	w, _ := NewEVM(xpub)
	if _, err := w.Address(1 << 31); err == nil {
		t.Error("hardened index accepted")
	}
	if _, err := AccountXpubFromMnemonic("too short", ""); err == nil {
		t.Error("short mnemonic accepted")
	}
}
