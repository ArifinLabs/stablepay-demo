package evm

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestParseTransfer(t *testing.T) {
	from := common.HexToAddress("0x1111111111111111111111111111111111111111")
	to := common.HexToAddress("0x2222222222222222222222222222222222222222")
	value := common.LeftPadBytes(big.NewInt(2_500_000).Bytes(), 32)
	good := types.Log{
		Address: common.HexToAddress("0x3333333333333333333333333333333333333333"),
		Topics:  []common.Hash{TransferTopic, common.BytesToHash(from.Bytes()), common.BytesToHash(to.Bytes())},
		Data:    value, BlockNumber: 7, Index: 3,
	}
	tr, ok := parseTransfer(good)
	if !ok || tr.Amount.String() != "2500000" || tr.From != from.Hex() || tr.To != to.Hex() || tr.LogIndex != 3 {
		t.Fatalf("parse = %+v, %v", tr, ok)
	}

	erc721 := good
	erc721.Topics = append(append([]common.Hash{}, good.Topics...), common.Hash{})
	erc721.Data = nil
	removed := good
	removed.Removed = true
	short := good
	short.Data = value[:31]
	other := good
	other.Topics = []common.Hash{{1}, good.Topics[1], good.Topics[2]}
	for name, l := range map[string]types.Log{"erc721": erc721, "removed": removed, "short data": short, "other event": other} {
		if _, ok := parseTransfer(l); ok {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestCanonical(t *testing.T) {
	got, err := Canonical("0xf39fd6e51aad88f6f4ce6ab8827279cfffb92266")
	if err != nil || got != "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266" {
		t.Fatalf("Canonical = %s, %v", got, err)
	}
	if _, err := Canonical("0x123"); err == nil {
		t.Fatal("short address accepted")
	}
}
