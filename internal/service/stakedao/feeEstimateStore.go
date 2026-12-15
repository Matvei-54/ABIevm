package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

const FeeEstimateVersion = 1
const FeeEstimateKeepPerWindow = 32
const FeeEstimateMaxBytes = 512 << 10
const weETHHistoricalModel = "historical_lp_supply_replayed_swap_fee_return"

var ErrFeeEstimateSchema = errors.New("fee_estimate_schema_unavailable_apply_000004")
var ErrFeeEstimateStorage = errors.New("fee_estimate_storage_unavailable")

// Implementations reuse the existing database pool. Lookup never recalculates yield.
type FeeEstimateStore interface {
	SaveFeeEstimate(context.Context, FeeEstimateRecord) error
	LatestFeeEstimate(context.Context, int64, common.Address, common.Address, uint64, uint64) (*FeeEstimateRecord, error)
}
type FeeEstimateRecord struct {
	Version  int                            `json:"version"`
	ChainID  int64                          `json:"chainId"`
	Pool     common.Address                 `json:"pool"`
	Gauge    common.Address                 `json:"gauge"`
	Estimate dto.WeETHHistoricalFeeEstimate `json:"estimate"`
}

func (r FeeEstimateRecord) Validate() error {
	e := r.Estimate
	if r.Version != FeeEstimateVersion || r.ChainID != 1 || r.Pool != weETHFeePool || r.Gauge != weETHFeeGauge || e.Status != "estimate_available" || e.Model != weETHHistoricalModel || (e.WindowDays != 1 && e.WindowDays != 7 && e.WindowDays != 30) || e.StartBlock == 0 || e.EndBlock <= e.StartBlock || e.EndBlock > math.MaxInt64 || e.StartTimestamp == 0 || e.EndTimestamp <= e.StartTimestamp || e.EndTimestamp > math.MaxInt64 || e.StartBlockHash == (common.Hash{}) || e.EndBlockHash == (common.Hash{}) || e.EstimatedAPR == nil || e.EstimatedAPY == nil || e.ObservedReturnPercent == nil || e.EstimatedLPFeesETH == nil || e.Liquidity == nil || e.Liquidity.Status != "verified" || e.SampleCount != len(e.Samples) || len(e.Samples) < 2 || len(e.Samples) > 21 {
		return errors.New("invalid completed fee estimate")
	}
	for _, number := range []*float64{e.EstimatedAPR, e.EstimatedAPY, e.ObservedReturnPercent} {
		if math.IsNaN(*number) || math.IsInf(*number, 0) || *number < 0 {
			return errors.New("invalid fee estimate return")
		}
	}
	fees, err := decimal.NewFromString(*e.EstimatedLPFeesETH)
	if err != nil || fees.IsNegative() {
		return errors.New("invalid fee estimate amount")
	}
	seconds := float64(e.EndTimestamp - e.StartTimestamp)
	apr := *e.ObservedReturnPercent * 31536000 / seconds
	apy := math.Expm1(math.Log1p(*e.ObservedReturnPercent/100)*31536000/seconds) * 100
	if math.IsNaN(apy) || math.IsInf(apy, 0) || math.Abs(apr-*e.EstimatedAPR) > 1e-8*math.Max(1, math.Abs(apr)) || math.Abs(apy-*e.EstimatedAPY) > 1e-8*math.Max(1, math.Abs(apy)) {
		return errors.New("inconsistent fee estimate annualization")
	}
	for i, p := range e.Samples {
		if p.BlockHash == (common.Hash{}) || p.BlockNumber < e.StartBlock || p.BlockNumber > e.EndBlock || p.Timestamp < e.StartTimestamp || p.Timestamp > e.EndTimestamp || i > 0 && (p.BlockNumber <= e.Samples[i-1].BlockNumber || p.Timestamp <= e.Samples[i-1].Timestamp) {
			return errors.New("invalid fee estimate samples")
		}
	}
	if e.Samples[0].BlockHash != e.StartBlockHash || e.Samples[0].BlockNumber != e.StartBlock || e.Samples[0].Timestamp != e.StartTimestamp || e.Samples[len(e.Samples)-1].BlockNumber != e.EndBlock || e.Samples[len(e.Samples)-1].Timestamp != e.EndTimestamp || e.Samples[len(e.Samples)-1].BlockHash != e.EndBlockHash {
		return errors.New("fee estimate boundary mismatch")
	}
	data, err := json.Marshal(r)
	if err != nil || len(data) > FeeEstimateMaxBytes {
		return errors.New("fee estimate payload exceeds bound")
	}
	return nil
}

func (s *StakeDAOService) persistWeETHTradingEstimate(ctx context.Context, result *dto.WeETHHistoricalFeeEstimate) {
	if s.trading == nil || result == nil || result.Status != "estimate_available" {
		return
	}
	result.Storage = &dto.FeeEstimateStorage{Backend: "memory", Status: "cached"}
	if s.trading.estimates == nil {
		return
	}
	record := FeeEstimateRecord{Version: FeeEstimateVersion, ChainID: 1, Pool: weETHFeePool, Gauge: weETHFeeGauge, Estimate: *result}
	record.Estimate.Storage = nil
	if err := record.Validate(); err != nil {
		result.Storage = &dto.FeeEstimateStorage{Backend: "postgres", Status: "unavailable", Reason: "fee_estimate_invalid"}
		return
	}
	saveCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := s.trading.estimates.SaveFeeEstimate(saveCtx, record)
	if err != nil {
		reason := "fee_estimate_storage_unavailable"
		if errors.Is(err, ErrFeeEstimateSchema) {
			reason = ErrFeeEstimateSchema.Error()
		}
		result.Storage = &dto.FeeEstimateStorage{Backend: "postgres", Status: "unavailable", Reason: reason}
		return
	}
	result.Storage = &dto.FeeEstimateStorage{Backend: "postgres", Status: "saved"}
}
