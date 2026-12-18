// Package hdwallet derives deposit addresses from an extended public key.
//
// The service only ever loads an account-level xpub (m/44'/60'/0'), which
// can derive every deposit address but cannot sign anything. The seed that
// controls the funds stays offline (or, in production, in an HSM/KMS used by
// a separate sweeping service). A leaked database or leaked API server
// environment therefore exposes no keys.
package hdwallet

import (
	"crypto/sha512"
	"errors"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/ethereum/go-ethereum/crypto"
	"golang.org/x/crypto/pbkdf2"
)

// accountDepth is the depth of m/44'/60'/0' (purpose, coin type, account).
const accountDepth = 3

// Deriver turns a derivation index into a deposit address.
type Deriver interface {
	Address(index uint32) (string, error)
}

// EVM derives Ethereum-style addresses at m/44'/60'/0'/0/index.
type EVM struct {
	external *hdkeychain.ExtendedKey // the m/44'/60'/0'/0 node
}

// NewEVM parses an account-level xpub. It refuses private extended keys so a
// seed can never be loaded into the service by mistake.
func NewEVM(xpub string) (*EVM, error) {
	key, err := hdkeychain.NewKeyFromString(strings.TrimSpace(xpub))
	if err != nil {
		return nil, fmt.Errorf("hdwallet: parse xpub: %w", err)
	}
	if key.IsPrivate() {
		return nil, errors.New("hdwallet: got a private extended key; give the service only the xpub")
	}
	if key.Depth() != accountDepth {
		return nil, fmt.Errorf("hdwallet: xpub depth is %d, want %d (account level m/44'/60'/0')", key.Depth(), accountDepth)
	}
	external, err := key.Derive(0)
	if err != nil {
		return nil, fmt.Errorf("hdwallet: derive external chain: %w", err)
	}
	return &EVM{external: external}, nil
}

// Address returns the checksummed address at m/44'/60'/0'/0/index.
// Hardened indexes are impossible from an xpub and are rejected.
func (w *EVM) Address(index uint32) (string, error) {
	if index >= hdkeychain.HardenedKeyStart {
		return "", fmt.Errorf("hdwallet: index %d out of range", index)
	}
	child, err := w.external.Derive(index)
	if err != nil {
		// BIP-32: about 1 in 2^127 indexes is invalid; the caller skips it.
		return "", fmt.Errorf("hdwallet: derive index %d: %w", index, err)
	}
	pub, err := child.ECPubKey()
	if err != nil {
		return "", fmt.Errorf("hdwallet: public key %d: %w", index, err)
	}
	return crypto.PubkeyToAddress(*pub.ToECDSA()).Hex(), nil
}

// AccountXpubFromMnemonic derives the account xpub m/44'/60'/0' from a
// BIP-39 mnemonic. It exists for local setup (`stablepay keys xpub`) and
// tests only; the running service never calls it. It does not check the
// mnemonic's BIP-39 checksum, so a typo yields a different, valid wallet.
func AccountXpubFromMnemonic(mnemonic, passphrase string) (string, error) {
	words := strings.Fields(mnemonic)
	if len(words) < 12 {
		return "", errors.New("hdwallet: mnemonic needs at least 12 words")
	}
	for _, w := range words {
		for _, r := range w {
			if r < 'a' || r > 'z' {
				return "", errors.New("hdwallet: only lower-case English BIP-39 words are supported")
			}
		}
	}
	// BIP-39 seed: PBKDF2-HMAC-SHA512, 2048 rounds, salt "mnemonic"+passphrase.
	// (NFKD normalisation is a no-op for ASCII words.)
	seed := pbkdf2.Key([]byte(strings.Join(words, " ")), []byte("mnemonic"+passphrase), 2048, 64, sha512.New)
	key, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	if err != nil {
		return "", fmt.Errorf("hdwallet: master key: %w", err)
	}
	for _, i := range []uint32{44, 60, 0} {
		if key, err = key.Derive(hdkeychain.HardenedKeyStart + i); err != nil {
			return "", fmt.Errorf("hdwallet: derive: %w", err)
		}
	}
	pub, err := key.Neuter()
	if err != nil {
		return "", err
	}
	return pub.String(), nil
}
