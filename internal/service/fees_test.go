package service

import (
	"testing"

	"github.com/abhisurya1c/Stocky/internal/config"
	"github.com/shopspring/decimal"
)

func defaultTestFeeSchedule() config.FeeSchedule {
	return config.FeeSchedule{
		BrokerageRate:   decimal.RequireFromString("0.0003"),
		BrokerageMaxINR: decimal.RequireFromString("20.0000"),
		STTRate:         decimal.RequireFromString("0.0010"),
		ExchangeTxnRate: decimal.RequireFromString("0.0000325"),
		SEBIFeeRate:     decimal.RequireFromString("0.000001"),
		StampDutyRate:   decimal.RequireFromString("0.00015"),
		GSTRate:         decimal.RequireFromString("0.1800"),
	}
}

func TestCalculateStockValue_Precision(t *testing.T) {
	qty := decimal.RequireFromString("1.234567")
	price := decimal.RequireFromString("2950.5000")

	val := CalculateStockValue(qty, price)
	// 1.234567 * 2950.5000 = 3642.5899335 -> RoundBank(4) = 3642.5899
	expected := decimal.RequireFromString("3642.5899")
	if !val.Equal(expected) {
		t.Fatalf("expected %s, got %s", expected, val)
	}
}

func TestCalculateFees_BalancesExactCashOutflow(t *testing.T) {
	sched := defaultTestFeeSchedule()
	gross := decimal.RequireFromString("10000.0000")

	fees := CalculateFees(gross, sched)

	// Brokerage = 10000 * 0.0003 = 3.0000 (below cap 20)
	if !fees.BrokerageINR.Equal(decimal.RequireFromString("3.0000")) {
		t.Fatalf("unexpected brokerage: %s", fees.BrokerageINR)
	}
	// STT = 10000 * 0.0010 = 10.0000
	if !fees.STTINR.Equal(decimal.RequireFromString("10.0000")) {
		t.Fatalf("unexpected STT: %s", fees.STTINR)
	}

	sumComponents := fees.BrokerageINR.
		Add(fees.STTINR).
		Add(fees.GSTINR).
		Add(fees.StampDutyINR).
		Add(fees.ExchangeFeeINR).
		Add(fees.SEBIFeeINR)

	if !sumComponents.Equal(fees.TotalFeesINR) {
		t.Fatalf("component sum %s != total fees %s", sumComponents, fees.TotalFeesINR)
	}
	if !gross.Add(fees.TotalFeesINR).Equal(fees.TotalCashOutflowINR) {
		t.Fatalf("gross + total fees %s != total cash outflow %s", gross.Add(fees.TotalFeesINR), fees.TotalCashOutflowINR)
	}
}

func TestCalculateFees_BrokerageCapApplied(t *testing.T) {
	sched := defaultTestFeeSchedule()
	// 100000 * 0.0003 = 30.0000, capped at 20.0000
	gross := decimal.RequireFromString("100000.0000")
	fees := CalculateFees(gross, sched)

	if !fees.BrokerageINR.Equal(decimal.RequireFromString("20.0000")) {
		t.Fatalf("expected brokerage capped at 20.0000, got %s", fees.BrokerageINR)
	}
}
