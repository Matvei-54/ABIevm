package stakedao

import (
	"context"
	"encoding/json"
	"math/big"
	"sync"
	"testing"

	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

type memoryFeeEstimateStore struct {
	mu      sync.Mutex
	record  *FeeEstimateRecord
	failure error
	saves   int
}

func (s *memoryFeeEstimateStore) SaveFeeEstimate(_ context.Context, r FeeEstimateRecord) error {
	if err := r.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != nil {
		return s.failure
	}
	raw, _ := json.Marshal(r)
	s.record = new(FeeEstimateRecord)
	_ = json.Unmarshal(raw, s.record)
	s.saves++
	return nil
}
func (s *memoryFeeEstimateStore) LatestFeeEstimate(_ context.Context, _ int64, _, _ common.Address, block, timestamp uint64) (*FeeEstimateRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != nil {
		return nil, s.failure
	}
	if s.record == nil || s.record.Estimate.EndBlock > block || s.record.Estimate.EndTimestamp > timestamp {
		return nil, nil
	}
	raw, _ := json.Marshal(s.record)
	var r FeeEstimateRecord
	_ = json.Unmarshal(raw, &r)
	return &r, nil
}
func TestWeETHCompletedEstimateSurvivesProcessCacheReset(t *testing.T) {
	s, f, end, diagnostic := newHistoricalWeETHFixture(t)
	store := &memoryFeeEstimateStore{}
	s.trading.estimates = store
	s.addWeETHFeeEstimate(context.Background(), end, 7, &diagnostic)
	h := diagnostic.Diagnostics.WeETHFees.Historical
	if h.Status != "estimate_available" || h.Storage == nil || h.Storage.Status != "saved" || store.saves != 1 {
		t.Fatalf("complete estimate not persisted: %+v", h)
	}
	scans, reads := len(f.scans), len(f.reads)
	// Recreate the service's process-local history cache, keeping only DB results.
	fresh := *s
	fresh.trading = newTradingHistoryService()
	fresh.trading.estimates = store
	pools := []dto.StakeDAOPool{{GaugeAddress: weETHFeeGauge, AssetAddress: weETHFeePool, ProtocolID: "0xc715e373", Yield: &dto.StakeDAOYieldBreakdown{}}}
	fresh.addTradingHistory(context.Background(), end, pools)
	got := pools[0].Yield.Trading
	if got.Estimate == nil || got.Status != "historical_estimate_available" || got.Estimate.Storage.Status != "loaded" || *got.Estimate.EstimatedAPR != *h.EstimatedAPR || *got.Estimate.EstimatedAPY != *h.EstimatedAPY || pools[0].APY != nil || len(f.scans) != scans || len(f.reads) != reads {
		t.Fatalf("reload lost yield, rescanned, or promoted an estimate: %+v", got)
	}
	// The older as-of request must not consume the saved future observation.
	older := &types.Header{Number: new(big.Int).Sub(end.Number, big.NewInt(1)), Time: end.Time}
	pools[0].Yield = &dto.StakeDAOYieldBreakdown{}
	fresh.addTradingHistory(context.Background(), older, pools)
	if pools[0].Yield.Trading.Estimate != nil {
		t.Fatal("database observation leaked into an older snapshot")
	}
	// Canonical-chain verification still applies after loading from storage.
	f.changeAfterRead = true
	pools[0].Yield = &dto.StakeDAOYieldBreakdown{}
	fresh.addTradingHistory(context.Background(), end, pools)
	if pools[0].Yield.Trading.Estimate != nil || pools[0].Yield.Trading.Reasons[0] != "historical_fee_observation_block_unavailable_or_changed" {
		t.Fatal("database observation bypassed canonical hash verification")
	}
}
func TestWeETHUnavailableStorageDoesNotInventOrDiscardYield(t *testing.T) {
	s, _, end, pool := newHistoricalWeETHFixture(t)
	store := &memoryFeeEstimateStore{failure: ErrFeeEstimateSchema}
	s.trading.estimates = store
	s.addWeETHFeeEstimate(context.Background(), end, 1, &pool)
	h := pool.Diagnostics.WeETHFees.Historical
	if h.Status != "estimate_available" || h.Storage == nil || h.Storage.Reason != ErrFeeEstimateSchema.Error() {
		t.Fatalf("storage failure discarded valid estimate: %+v", h)
	}
	fresh := *s
	fresh.trading = newTradingHistoryService()
	fresh.trading.estimates = store
	pools := []dto.StakeDAOPool{{GaugeAddress: weETHFeeGauge, AssetAddress: weETHFeePool, ProtocolID: "0xc715e373", Yield: &dto.StakeDAOYieldBreakdown{}}}
	fresh.addTradingHistory(context.Background(), end, pools)
	if pools[0].Yield.Trading.Estimate != nil || pools[0].Yield.Trading.Reasons[0] != ErrFeeEstimateSchema.Error() {
		t.Fatal("missing schema was presented as zero or a cache miss")
	}
	h.Status = "unavailable"
	s.persistWeETHTradingEstimate(context.Background(), h)
	if store.saves != 0 {
		t.Fatal("incomplete estimate persisted")
	}
}
func TestFeeEstimateValidationRejectsChangedAnnualization(t *testing.T) {
	s, _, end, pool := newHistoricalWeETHFixture(t)
	s.addWeETHFeeEstimate(context.Background(), end, 1, &pool)
	record := FeeEstimateRecord{Version: 1, ChainID: 1, Pool: weETHFeePool, Gauge: weETHFeeGauge, Estimate: *pool.Diagnostics.WeETHFees.Historical}
	if err := record.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := *record.Estimate.EstimatedAPR + 1
	record.Estimate.EstimatedAPR = &bad
	if record.Validate() == nil {
		t.Fatal("inconsistent cached annualization accepted")
	}
}
