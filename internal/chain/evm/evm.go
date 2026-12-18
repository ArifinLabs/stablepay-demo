// Package evm implements chain.Chain for Ethereum-compatible chains with
// go-ethereum's JSON-RPC client.
package evm

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/ArifinLabs/stablepay-demo/internal/chain"
	"github.com/ArifinLabs/stablepay-demo/internal/money"
)

// TransferTopic is keccak256("Transfer(address,address,uint256)").
var TransferTopic = crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))

// balanceOfSelector is the first 4 bytes of keccak256("balanceOf(address)").
var balanceOfSelector = crypto.Keccak256([]byte("balanceOf(address)"))[:4]

type Client struct {
	rpc     *ethclient.Client
	chainID uint64
}

var _ chain.Chain = (*Client)(nil)

// Dial connects and reads the chain ID, which becomes part of the chain's
// name so Sepolia and Anvil data can never be mixed up.
func Dial(ctx context.Context, url string) (*Client, error) {
	rpc, err := ethclient.DialContext(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("evm: dial: %w", err)
	}
	id, err := rpc.ChainID(ctx)
	if err != nil {
		rpc.Close()
		return nil, fmt.Errorf("evm: chain id: %w", err)
	}
	return &Client{rpc: rpc, chainID: id.Uint64()}, nil
}

func (c *Client) Close()                 { c.rpc.Close() }
func (c *Client) ChainID() uint64        { return c.chainID }
func (c *Client) RPC() *ethclient.Client { return c.rpc }
func (c *Client) ID() string             { return fmt.Sprintf("evm:%d", c.chainID) }

func ref(h *types.Header) chain.BlockRef {
	return chain.BlockRef{
		Number:     h.Number.Uint64(),
		Hash:       h.Hash().Hex(),
		ParentHash: h.ParentHash.Hex(),
		Time:       time.Unix(int64(h.Time), 0).UTC(),
	}
}

func (c *Client) Head(ctx context.Context) (chain.BlockRef, error) {
	h, err := c.rpc.HeaderByNumber(ctx, nil)
	if err != nil {
		return chain.BlockRef{}, fmt.Errorf("evm: head: %w", err)
	}
	return ref(h), nil
}

func (c *Client) BlockAt(ctx context.Context, n uint64) (chain.BlockRef, error) {
	h, err := c.rpc.HeaderByNumber(ctx, new(big.Int).SetUint64(n))
	if errors.Is(err, ethereum.NotFound) {
		return chain.BlockRef{}, chain.ErrBlockNotFound
	}
	if err != nil {
		return chain.BlockRef{}, fmt.Errorf("evm: block %d: %w", n, err)
	}
	return ref(h), nil
}

// Transfers filters by token contract and the Transfer topic only, and lets
// the caller match recipients. Putting every deposit address into the topic
// filter would not scale and would need re-subscribing per new invoice.
func (c *Client) Transfers(ctx context.Context, from, to uint64, tokens []string) ([]chain.Transfer, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	addrs := make([]common.Address, len(tokens))
	for i, t := range tokens {
		addrs[i] = common.HexToAddress(t)
	}
	logs, err := c.rpc.FilterLogs(ctx, ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from),
		ToBlock:   new(big.Int).SetUint64(to),
		Addresses: addrs,
		Topics:    [][]common.Hash{{TransferTopic}},
	})
	if err != nil {
		return nil, fmt.Errorf("evm: logs %d-%d: %w", from, to, err)
	}
	out := make([]chain.Transfer, 0, len(logs))
	for _, l := range logs {
		t, ok := parseTransfer(l)
		if ok {
			out = append(out, t)
		}
	}
	return out, nil
}

// parseTransfer decodes an ERC-20 Transfer log. ERC-721 also emits a
// "Transfer" event with the same signature but 4 topics; those, removed
// logs and malformed data are skipped.
func parseTransfer(l types.Log) (chain.Transfer, bool) {
	if l.Removed || len(l.Topics) != 3 || l.Topics[0] != TransferTopic || len(l.Data) != 32 {
		return chain.Transfer{}, false
	}
	amount, err := money.FromBig(new(big.Int).SetBytes(l.Data))
	if err != nil {
		return chain.Transfer{}, false
	}
	return chain.Transfer{
		BlockNumber: l.BlockNumber,
		BlockHash:   l.BlockHash.Hex(),
		TxHash:      l.TxHash.Hex(),
		LogIndex:    l.Index,
		Token:       l.Address.Hex(),
		From:        common.BytesToAddress(l.Topics[1].Bytes()).Hex(),
		To:          common.BytesToAddress(l.Topics[2].Bytes()).Hex(),
		Amount:      amount,
	}, true
}

func (c *Client) BalanceAt(ctx context.Context, token, holder string, block uint64) (money.Amount, error) {
	to := common.HexToAddress(token)
	data := append(append([]byte{}, balanceOfSelector...), common.LeftPadBytes(common.HexToAddress(holder).Bytes(), 32)...)
	out, err := c.rpc.CallContract(ctx, ethereum.CallMsg{To: &to, Data: data}, new(big.Int).SetUint64(block))
	if err != nil {
		return money.Amount{}, fmt.Errorf("evm: balanceOf(%s) on %s: %w", holder, token, err)
	}
	if len(out) != 32 {
		return money.Amount{}, fmt.Errorf("evm: balanceOf returned %d bytes", len(out))
	}
	return money.FromBig(new(big.Int).SetBytes(out))
}

// CanonicalAddress returns the EIP-55 checksummed form.
func (c *Client) CanonicalAddress(addr string) (string, error) { return Canonical(addr) }

// Canonical returns the EIP-55 checksummed form of a hex address.
func Canonical(addr string) (string, error) {
	if !common.IsHexAddress(addr) {
		return "", fmt.Errorf("evm: %q is not an address", addr)
	}
	return common.HexToAddress(addr).Hex(), nil
}

// decimalsSelector is the first 4 bytes of keccak256("decimals()").
var decimalsSelector = crypto.Keccak256([]byte("decimals()"))[:4]

// Decimals reads a token's decimals from the contract, so configuration
// cannot disagree with the chain about what a minor unit is.
func (c *Client) Decimals(ctx context.Context, token string) (int, error) {
	to := common.HexToAddress(token)
	out, err := c.rpc.CallContract(ctx, ethereum.CallMsg{To: &to, Data: decimalsSelector}, nil)
	if err != nil {
		return 0, fmt.Errorf("evm: decimals() on %s: %w", token, err)
	}
	if len(out) != 32 {
		return 0, fmt.Errorf("evm: decimals() on %s returned %d bytes; is it an ERC-20 contract?", token, len(out))
	}
	d := new(big.Int).SetBytes(out)
	if !d.IsUint64() || d.Uint64() > 36 {
		return 0, fmt.Errorf("evm: decimals() on %s returned %s", token, d)
	}
	return int(d.Uint64()), nil
}
