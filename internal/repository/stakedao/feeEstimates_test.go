package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"testing"

	service "ABIevm/internal/service/stakedao"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
)

func testFeeEstimate(block uint64, days int) service.FeeEstimateRecord {
	start, finish := common.BigToHash(new(big.Int).SetUint64(block-100)), common.BigToHash(new(big.Int).SetUint64(block))
	ts := uint64(1800000000) + block
	begin := ts - uint64(days)*86400
	zero := float64(0)
	fees := "0"
	return service.FeeEstimateRecord{Version: 1, ChainID: 1, Pool: common.HexToAddress("0xdb74dfdd3bb46be8ce6c33dc9d82777bcfc3ded5"), Gauge: common.HexToAddress("0x053df3e4d0ced9a3bf0494f97e83ce1f13bdc0e2"), Estimate: dto.WeETHHistoricalFeeEstimate{
		Status: "estimate_available", Model: "historical_lp_supply_replayed_swap_fee_return", Scope: "sampled_swap_fees_only", WindowDays: days, StartBlock: block - 100, EndBlock: block, StartBlockHash: start, EndBlockHash: finish, StartTimestamp: begin, EndTimestamp: ts, EstimatedAPR: &zero, EstimatedAPY: &zero, ObservedReturnPercent: &zero, EstimatedLPFeesETH: &fees, Liquidity: &dto.WeETHLiquidityHistory{Status: "verified"}, SampleCount: 2, Samples: []dto.WeETHFeeSample{{BlockNumber: block - 100, BlockHash: start, Timestamp: begin}, {BlockNumber: block, BlockHash: finish, Timestamp: ts}},
	}}
}
func migrateFeeEstimates(t *testing.T, r *RegistryPostgres) {
	t.Helper()
	raw, err := os.ReadFile("migrations/000004_fee_estimates.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.pool.Exec(context.Background(), string(raw)); err != nil {
		t.Fatal(err)
	}
}
func TestPostgresFeeEstimateSaveReloadAsOfAndRetention(t *testing.T) {
	r, dsn := postgresFixture(t)
	migrateFeeEstimates(t, r)
	ctx := context.Background()
	row := testFeeEstimate(2000, 7)
	if err := r.SaveFeeEstimate(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := r.SaveFeeEstimate(ctx, row); err != nil {
		t.Fatal(err)
	}
	// A new pool connection simulates service restart against the same schema.
	reopened, err := OpenRegistryPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.LatestFeeEstimate(ctx, 1, row.Pool, row.Gauge, 2000, row.Estimate.EndTimestamp)
	if err != nil || got == nil || got.Estimate.EndBlock != 2000 || got.Estimate.WindowDays != 7 {
		t.Fatalf("stored estimate unavailable after reopen: %+v %v", got, err)
	}
	before, _ := reopened.LatestFeeEstimate(ctx, 1, row.Pool, row.Gauge, 1999, row.Estimate.EndTimestamp)
	future, _ := reopened.LatestFeeEstimate(ctx, 1, row.Pool, row.Gauge, 2000, row.Estimate.EndTimestamp-1)
	if before != nil || future != nil {
		t.Fatal("future estimate leaked across block/time filter")
	}
	for i := uint64(2001); i <= 2035; i++ {
		if err := r.SaveFeeEstimate(ctx, testFeeEstimate(i, 7)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.SaveFeeEstimate(ctx, testFeeEstimate(2035, 30)); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM stakedao_fee_estimates WHERE window_days=7`).Scan(&count); err != nil || count != 32 {
		t.Fatal("retention or idempotency failed", count, err)
	}
	got, err = reopened.LatestFeeEstimate(ctx, 1, row.Pool, row.Gauge, 2035, 1800002035)
	if err != nil || got.Estimate.WindowDays != 30 {
		t.Fatal("tie did not prefer wider window", err)
	}
	got.Estimate.Status = "unavailable"
	if err := r.SaveFeeEstimate(ctx, *got); err == nil {
		t.Fatal("incomplete estimate persisted")
	}
	var logical, physical int64
	if err := r.pool.QueryRow(ctx, `SELECT sum(octet_length(payload::text)),sum(pg_column_size(payload)) FROM stakedao_fee_estimates`).Scan(&logical, &physical); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(row)
	t.Logf("fixture row JSON=%d bytes; retained payload logical=%d stored=%d bytes", len(raw), logical, physical)
}
func TestPostgresFeeEstimateMissingSchemaIsOptional(t *testing.T) {
	r, _ := postgresFixture(t)
	row := testFeeEstimate(2000, 7)
	ctx := context.Background()
	if err := r.SaveFeeEstimate(ctx, row); !errors.Is(err, service.ErrFeeEstimateSchema) {
		t.Fatal("missing optional migration not classified", err)
	}
	_, err := r.LatestFeeEstimate(ctx, 1, row.Pool, row.Gauge, 2000, row.Estimate.EndTimestamp)
	if !errors.Is(err, service.ErrFeeEstimateSchema) {
		t.Fatal("missing migration hidden on read", err)
	}
}
