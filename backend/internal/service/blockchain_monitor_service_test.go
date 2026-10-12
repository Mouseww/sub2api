package service

import (
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
)

func TestPickBestTransfer_PrefersExactThenMinimalOverpay(t *testing.T) {
	createdAt := time.Date(2026, 9, 10, 13, 0, 0, 0, time.UTC)
	transfers := []chainTransfer{
		{TxHash: "under", ToAddress: "0xabc", Amount: 0.5, Timestamp: createdAt.Add(1 * time.Minute), Confirmed: true, Confirmations: 20},
		{TxHash: "over-big", ToAddress: "0xabc", Amount: 5, Timestamp: createdAt.Add(2 * time.Minute), Confirmed: true, Confirmations: 20},
		{TxHash: "over-small", ToAddress: "0xabc", Amount: 2, Timestamp: createdAt.Add(3 * time.Minute), Confirmed: true, Confirmations: 20},
		{TxHash: "exact", ToAddress: "0xabc", Amount: 1, Timestamp: createdAt.Add(4 * time.Minute), Confirmed: true, Confirmations: 20},
	}

	got := pickBestTransfer(transfers, "0xabc", 1, createdAt, 12)
	if got == nil {
		t.Fatal("expected a transfer")
	}
	if got.TxHash != "exact" {
		t.Fatalf("want exact, got %s amount=%v", got.TxHash, got.Amount)
	}

	got = pickBestTransfer(transfers[:3], "0xabc", 1, createdAt, 12)
	if got == nil || got.TxHash != "over-small" || got.Amount != 2 {
		t.Fatalf("want over-small/2, got %#v", got)
	}
}

func TestUSDTPaymentTypesForNetwork(t *testing.T) {
	types := usdtPaymentTypesForNetwork("ERC20")
	if len(types) != 2 || types[0] != "usdt_erc20" || types[1] != "usdt" {
		t.Fatalf("unexpected erc20 types: %#v", types)
	}
	types = usdtPaymentTypesForNetwork("TRC20")
	if len(types) != 2 || types[0] != "usdt_trc20" || types[1] != "usdt" {
		t.Fatalf("unexpected trc20 types: %#v", types)
	}
}

func TestOrderMatchesNetwork(t *testing.T) {
	erc20 := "ERC20"
	addr := "0x8aa64a69eda67b9eb55d429795bb5625787e7454"
	order := &dbent.PaymentOrder{
		PaymentType:   "usdt_erc20",
		CryptoNetwork: &erc20,
		CryptoAddress: &addr,
	}
	if !orderMatchesNetwork(order, "ERC20", addr) {
		t.Fatal("expected ERC20 match by crypto_network")
	}
	if orderMatchesNetwork(order, "TRC20", addr) {
		t.Fatal("did not expect TRC20 match")
	}

	// legacy bare usdt with qr_code address
	order = &dbent.PaymentOrder{
		PaymentType: "usdt",
		QrCode:      strPtr(addr + "?amount=1.5"),
	}
	if !orderMatchesNetwork(order, "ERC20", addr) {
		t.Fatal("expected legacy address match")
	}
}

func TestResolveOrderDepositAddress(t *testing.T) {
	addr := "0xabc"
	order := &dbent.PaymentOrder{CryptoAddress: &addr, QrCode: "ignored?amount=1"}
	if got := resolveOrderDepositAddress(order, "fallback"); got != "0xabc" {
		t.Fatalf("got %s", got)
	}
	order = &dbent.PaymentOrder{QrCode: strPtr("0xdef?amount=2")}
	if got := resolveOrderDepositAddress(order, "fallback"); got != "0xdef" {
		t.Fatalf("got %s", got)
	}
}


func strPtr(v string) *string { return &v }
