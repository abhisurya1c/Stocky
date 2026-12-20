package service

import (
	"github.com/abhisurya1c/Stocky/internal/config"
	"github.com/abhisurya1c/Stocky/internal/domain"
	"github.com/shopspring/decimal"
)

// CalculateStockValue computes quantity * unitPrice rounded cleanly to INR scale (4 decimal places).
// Uses banker's rounding (half-to-even) to avoid cumulative systematic bias across high-volume valuations.
func CalculateStockValue(quantity, unitPriceINR decimal.Decimal) decimal.Decimal {
	return quantity.Mul(unitPriceINR).RoundBank(domain.INRScale)
}

// CalculateFees computes all NSE/BSE brokerage, taxes, and regulatory charges paid internally by Stocky.
// Note: These fees are never deducted from the user's stock units.
func CalculateFees(grossValueINR decimal.Decimal, schedule config.FeeSchedule) domain.FeeBreakdown {
	absGross := grossValueINR.Abs()
	if absGross.IsZero() {
		zero := decimal.Zero.Round(domain.INRScale)
		return domain.FeeBreakdown{
			BrokerageINR:        zero,
			STTINR:              zero,
			GSTINR:              zero,
			StampDutyINR:        zero,
			ExchangeFeeINR:      zero,
			SEBIFeeINR:          zero,
			TotalFeesINR:        zero,
			TotalCashOutflowINR: zero,
		}
	}

	brokerage := absGross.Mul(schedule.BrokerageRate).RoundBank(domain.INRScale)
	if schedule.BrokerageMaxINR.GreaterThan(decimal.Zero) && brokerage.GreaterThan(schedule.BrokerageMaxINR) {
		brokerage = schedule.BrokerageMaxINR.RoundBank(domain.INRScale)
	}

	stt := absGross.Mul(schedule.STTRate).RoundBank(domain.INRScale)
	exchangeFee := absGross.Mul(schedule.ExchangeTxnRate).RoundBank(domain.INRScale)
	sebiFee := absGross.Mul(schedule.SEBIFeeRate).RoundBank(domain.INRScale)
	stampDuty := absGross.Mul(schedule.StampDutyRate).RoundBank(domain.INRScale)

	// GST applies on brokerage + exchange txn + SEBI fees per Indian equity delivery norms.
	gstBase := brokerage.Add(exchangeFee).Add(sebiFee)
	gst := gstBase.Mul(schedule.GSTRate).RoundBank(domain.INRScale)

	totalFees := brokerage.Add(stt).Add(gst).Add(stampDuty).Add(exchangeFee).Add(sebiFee).RoundBank(domain.INRScale)
	totalOutflow := absGross.Add(totalFees).RoundBank(domain.INRScale)

	return domain.FeeBreakdown{
		BrokerageINR:        brokerage,
		STTINR:              stt,
		GSTINR:              gst,
		StampDutyINR:        stampDuty,
		ExchangeFeeINR:      exchangeFee,
		SEBIFeeINR:          sebiFee,
		TotalFeesINR:        totalFees,
		TotalCashOutflowINR: totalOutflow,
	}
}
