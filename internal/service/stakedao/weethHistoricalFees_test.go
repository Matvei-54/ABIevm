package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strings"
	"sync"
	"testing"

	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"
)

func TestHistoricalWeETHFeesUsePerTradeCapitalAndExcludeUnderlyingGrowth(t *testing.T) {
	point := func(block, timestamp int64, capital, rate, fee string) weETHHistoricalPoint {
		return weETHHistoricalPoint{&types.Header{Number: big.NewInt(block), Time: uint64(timestamp)}, weETHFeeReference{
			capital: decimal.RequireFromString(capital), rates: [2]decimal.Decimal{decimal.NewFromInt(1), decimal.RequireFromString(rate)},
			fee: decimal.RequireFromString(fee), admin: decimal.RequireFromString("0.5"),
			lpSupply: new(big.Int).Mul(big.NewInt(100), big.NewInt(1000000000000000000)),
		}}
	}
	points := []weETHHistoricalPoint{point(100, 1000, "100", "2", "0.001"), point(300, 1200, "200", "4", "0.003")}
	swaps := []decodedCurveSwap{
		{Log: types.Log{BlockNumber: 200}, Bought: 1, Net: big.NewInt(1000000000000000000)},
		{Log: types.Log{BlockNumber: 300}, Bought: 0, Net: big.NewInt(1000000000000000000)},
	}
	fees, feeReturn, err := historicalWeETHFeeReturn(points, swaps)
	// Independent rational oracle: middle swap costs 3/998 ETH with 150 ETH
	// capital; the final swap costs 3/1994 ETH with 200 ETH capital.
	wantFees := new(big.Rat).Add(big.NewRat(3, 998), big.NewRat(3, 1994))
	wantReturn := new(big.Rat).Add(big.NewRat(1, 49900), big.NewRat(3, 398800))
	ff, _ := fees.Float64()
	fr, _ := feeReturn.Float64()
	wf, _ := wantFees.Float64()
	wr, _ := wantReturn.Float64()
	if err != nil || math.Abs(ff-wf) > 1e-16 || math.Abs(fr-wr) > 1e-18 {
		t.Fatalf("historical fee/capital interpolation failed: %s %s %v", fees, feeReturn, err)
	}
	fees, feeReturn, err = historicalWeETHFeeReturn(points, nil)
	if err != nil || !fees.IsZero() || !feeReturn.IsZero() {
		t.Fatal("weETH appreciation without swaps became trading income")
	}
	for _, bad := range []decodedCurveSwap{
		{Log: types.Log{BlockNumber: 100}, Bought: 0, Net: big.NewInt(1)},
		{Log: types.Log{BlockNumber: 301}, Bought: 0, Net: big.NewInt(1)},
		{Log: types.Log{BlockNumber: 200}, Bought: 2, Net: big.NewInt(1)},
		{Log: types.Log{BlockNumber: 200}, Bought: 0, Net: big.NewInt(-1)},
	} {
		if _, _, err := historicalWeETHFeeReturn(points, []decodedCurveSwap{bad}); err == nil {
			t.Fatal("invalid swap accepted")
		}
	}
	points[1].ref.capital = decimal.Zero
	if _, _, err := historicalWeETHFeeReturn(points, swaps); err == nil {
		t.Fatal("invalid denominator accepted")
	}
}

type historicalWeETHFixture struct {
	*feeModelRPC
	reads           []uint64
	changing        bool
	archiveBefore   uint64
	changeAfterRead bool
	stateRead       map[uint64]bool
}

func (f *historicalWeETHFixture) CallContract(ctx context.Context, call ethereum.CallMsg, block *big.Int) ([]byte, error) {
	n := block.Uint64()
	f.reads = append(f.reads, n)
	if n < f.archiveBefore {
		return nil, errors.New("historical state unavailable: https://provider.example/private-api-key")
	}
	if f.stateRead == nil {
		f.stateRead = make(map[uint64]bool)
	}
	f.stateRead[n] = true
	output, err := f.feeModelRPC.CallContract(ctx, call, block)
	if err != nil || !f.changing || n >= f.latest-3600 {
		return output, err
	}
	aggregate, _ := abi.JSON(strings.NewReader(stakeDAOMulticallABI))
	inputs, _ := aggregate.Methods["aggregate3"].Inputs.Unpack(call.Data[4:])
	calls := *abi.ConvertType(inputs[0], new([]multicallInput)).(*[]multicallInput)
	outputs, _ := aggregate.Methods["aggregate3"].Outputs.Unpack(output)
	results := *abi.ConvertType(outputs[0], new([]multicallOutput)).(*[]multicallOutput)
	pool, _ := abi.JSON(strings.NewReader(weETHFeeABI))
	for i, sub := range calls {
		method, err := pool.MethodById(sub.CallData[:4])
		if err != nil {
			continue
		}
		var values []interface{}
		switch method.Name {
		case "balances":
			values = []interface{}{big.NewInt(5000000000000000000)}
		case "stored_rates":
			values = []interface{}{[]*big.Int{big.NewInt(1000000000000000000), big.NewInt(1100000000000000000)}}
		case "dynamic_fee":
			values = []interface{}{big.NewInt(20000000)}
		}
		if values != nil {
			results[i].ReturnData, err = method.Outputs.Pack(values...)
			if err != nil {
				return nil, err
			}
		}
	}
	return aggregate.Methods["aggregate3"].Outputs.Pack(results)
}

func (f *historicalWeETHFixture) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	h, err := f.fixtureRPC.HeaderByNumber(ctx, n)
	if err == nil && f.changeAfterRead && f.stateRead[n.Uint64()] {
		h.Extra = []byte("changed after historical eth_call")
	}
	return h, err
}

func (f *historicalWeETHFixture) FilterLogs(_ context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scans = append(f.scans, q)
	var rows []types.Log
	for _, entry := range f.logs {
		if entry.BlockNumber >= q.FromBlock.Uint64() && entry.BlockNumber <= q.ToBlock.Uint64() && len(entry.Topics) > 0 && entry.Topics[0] == q.Topics[0][0] {
			rows = append(rows, entry)
		}
	}
	return rows, nil
}

func newHistoricalWeETHFixture(t *testing.T) (*StakeDAOService, *historicalWeETHFixture, *types.Header, dto.StakeDAOPool) {
	t.Helper()
	s, base, end := newFeeModelFixture(t)
	f := &historicalWeETHFixture{feeModelRPC: base}
	s.client = f
	parsed, _ := abi.JSON(strings.NewReader(weETHFeeABI))
	event := parsed.Events["TokenExchange"]
	data, err := event.Inputs.NonIndexed().Pack(big.NewInt(0), big.NewInt(1000000000000000000), big.NewInt(1), big.NewInt(1000000000000000000))
	if err != nil {
		t.Fatal(err)
	}
	n := f.latest - 3600
	header, _ := f.HeaderByNumber(context.Background(), new(big.Int).SetUint64(n))
	f.logs = []types.Log{{Address: weETHFeePool, BlockNumber: n, BlockHash: header.Hash(), TxHash: common.HexToHash("0x123"), Topics: []common.Hash{event.ID, common.HexToHash("0x44")}, Data: data}}
	apr := float64(3)
	pool := dto.StakeDAOPool{GaugeAddress: weETHFeeGauge, AssetAddress: weETHFeePool, ProtocolID: "0xc715e373", APR: &apr, Yield: &dto.StakeDAOYieldBreakdown{Trading: tradingUnavailable("unsupported_pool_model")}}
	return s, f, end, pool
}

func TestHistoricalWeETHReportAnnualizesFeesAndReusesHashCachedState(t *testing.T) {
	s, f, end, pool := newHistoricalWeETHFixture(t)
	// Duplicate identical log must be counted once by both models.
	f.logs = append(f.logs, f.logs[0])
	s.addWeETHFeeEstimate(context.Background(), end, 1, &pool)
	d := pool.Diagnostics.WeETHFees
	h := d.Historical
	if h.Status != "estimate_available" || h.SampleCount != 5 || len(h.Samples) != 5 || d.Swaps == nil || *d.Swaps != 1 || h.EstimatedAPR == nil || h.EstimatedAPY == nil || h.ObservedReturnPercent == nil || *h.EstimatedAPR != *d.EstimatedAPR {
		t.Fatalf("historical report incomplete: %+v", h)
	}
	// 1 net weETH -> 1/999 ETH in fees / 300 ETH capital.
	feeReturn := 1.0 / 299700
	wantAPY := math.Expm1(math.Log1p(feeReturn)*365) * 100
	if math.Abs(*h.EstimatedAPR-feeReturn*36500) > 1e-12 || math.Abs(*h.EstimatedAPY-wantAPY) > 1e-12 || math.Abs(*h.ObservedReturnPercent-feeReturn*100) > 1e-12 {
		t.Fatal("annualization/compounding is incorrect")
	}
	if pool.Yield.Trading.Estimate != h || pool.Yield.Trading.Status != "estimate_available" || pool.APY != nil || pool.Yield.Trading.APY != nil || pool.APR == nil || *pool.APR != 3 {
		t.Fatal("estimate mixed into confirmed APR/APY")
	}
	before := len(f.reads)
	s.addWeETHFeeEstimate(context.Background(), end, 1, &pool)
	if len(f.reads) != before || pool.Diagnostics.WeETHFees.Historical.Status != "estimate_available" {
		t.Fatal("unchanged historical state was fetched again")
	}
	// Concurrent warmed reads exercise shared cache ownership under -race.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.weETHFeeReferenceAt(context.Background(), end); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	other := *end
	other.Extra = []byte("replacement block")
	if _, err := s.weETHFeeReferenceAt(context.Background(), &other); err == nil || len(f.reads) != before+1 {
		t.Fatal("cache reused another hash or cached state against an unverified header")
	}
}

func TestHistoricalWeETHUsesPastStateAndBoundsThirtyDaySampling(t *testing.T) {
	s, f, end, pool := newHistoricalWeETHFixture(t)
	f.changing = true
	s.addWeETHFeeEstimate(context.Background(), end, 30, &pool)
	d := pool.Diagnostics.WeETHFees
	h := d.Historical
	if h.Status != "estimate_available" || h.SampleCount != 17 || len(f.reads) != 17 || h.EstimatedAPR == nil || *h.EstimatedAPR <= *d.EstimatedAPR || h.Samples[0].CapitalETH == h.Samples[16].CapitalETH || h.Samples[0].WeETHRate == h.Samples[16].WeETHRate || h.Samples[0].DynamicFeeFraction == h.Samples[16].DynamicFeeFraction {
		t.Fatalf("historical changes ignored or sample count unbounded: %+v", h)
	}
	for i := 1; i < len(h.Samples); i++ {
		if h.Samples[i].BlockNumber <= h.Samples[i-1].BlockNumber || h.Samples[i].Timestamp <= h.Samples[i-1].Timestamp || h.Samples[i].BlockHash == (common.Hash{}) {
			t.Fatal("invalid sample provenance")
		}
	}
	if h.MaxSampleGapSeconds != 30*86400/16 || pool.APY != nil {
		t.Fatal("sampling resolution hidden or estimate promoted to APY")
	}
}

func TestHistoricalWeETHMissingStateOrReorgKeepsEstimateUnavailable(t *testing.T) {
	for _, scenario := range []string{"archive", "reorg", "empty"} {
		t.Run(scenario, func(t *testing.T) {
			s, f, end, pool := newHistoricalWeETHFixture(t)
			switch scenario {
			case "archive":
				f.archiveBefore = f.latest - 3600
			case "reorg":
				f.changeAfterRead = true
			case "empty":
				f.logs = nil
				f.changing = true
			}
			s.addWeETHFeeEstimate(context.Background(), end, 1, &pool)
			h := pool.Diagnostics.WeETHFees.Historical
			if scenario == "empty" {
				if h.Status != "estimate_available" || h.EstimatedAPR == nil || *h.EstimatedAPR != 0 || h.EstimatedAPY == nil || *h.EstimatedAPY != 0 {
					t.Fatal("rate growth with no swaps became trading yield")
				}
			} else if h.Status != "unavailable" || h.EstimatedAPR != nil || h.EstimatedAPY != nil || h.EstimatedLPFeesETH != nil || len(h.Reasons) == 0 {
				t.Fatalf("incomplete/changed history became a valid estimate: %+v", h)
			}
			raw, _ := json.Marshal(pool)
			if strings.Contains(string(raw), "private-api-key") || strings.Contains(string(raw), "provider.example") || pool.APY != nil || *pool.APR != 3 {
				t.Fatal("provider data exposed or confirmed rates changed")
			}
		})
	}
}

func TestHistoricalWeETHRefinementDoesNotExhaustDiagnosticBudget(t *testing.T) {
	s, f, end, _ := newHistoricalWeETHFixture(t)
	sample := newSampleRPC(f)
	sample.remaining = 67 // 17 samples need at most 64 RPC plus caller reserves.
	s.client = sample
	start := &types.Header{Number: big.NewInt(84000), Time: end.Time - 30*86400}
	result := newWeETHHistoricalEstimate()
	parsed, _ := abi.JSON(strings.NewReader(weETHFeeABI))
	s.addWeETHHistoricalEstimate(context.Background(), start, end, 30, nil, parsed, weETHFeeReference{}, result)
	if result.Status != "unavailable" || len(result.Reasons) != 1 || result.Reasons[0] != "historical_fee_rpc_budget_insufficient" || sample.exhausted || sample.remaining != 67 || len(f.reads) != 0 {
		t.Fatal("optional refinement exhausted the response budget")
	}
}

func TestWeETHFullResponseReadsOnlyCompletedHistoricalObservations(t *testing.T) {
	s, f, end, diagnostic := newHistoricalWeETHFixture(t)
	s.addWeETHFeeEstimate(context.Background(), end, 1, &diagnostic)
	s.addWeETHFeeEstimate(context.Background(), end, 7, &diagnostic)
	if diagnostic.Diagnostics.WeETHFees.Historical.Status != "estimate_available" {
		t.Fatal("diagnostic did not produce historical estimate")
	}
	reads, scans := len(f.reads), len(f.scans)
	// The next HTTP request gets a new worker, sharing only the history service.
	worker := *s
	newPool := func() []dto.StakeDAOPool {
		return []dto.StakeDAOPool{{GaugeAddress: weETHFeeGauge, AssetAddress: weETHFeePool, ProtocolID: "0xc715e373", Yield: &dto.StakeDAOYieldBreakdown{}}}
	}
	pools := newPool()
	worker.addTradingHistory(context.Background(), end, pools)
	result := pools[0].Yield.Trading
	if result.Status != "historical_estimate_available" || result.Estimate == nil || result.Estimate.WindowDays != 7 || result.Estimate.EndBlock != end.Number.Uint64() || result.Estimate.EndTimestamp != end.Time || result.APY != nil || pools[0].APY != nil || len(f.reads) != reads || len(f.scans) != scans {
		t.Fatalf("full path rescanned or lost observation provenance: %+v", result)
	}
	// A response or its diagnostic producer cannot mutate another request's data.
	*result.Estimate.EstimatedAPY = 999
	*diagnostic.Diagnostics.WeETHFees.Historical.EstimatedAPY = 999
	pools = newPool()
	worker.addTradingHistory(context.Background(), end, pools)
	if pools[0].Yield.Trading.Estimate == nil || *pools[0].Yield.Trading.Estimate.EstimatedAPY == 999 {
		t.Fatal("mutable response poisoned the observation cache")
	}
	for _, asOf := range []*types.Header{
		{Number: new(big.Int).Sub(end.Number, big.NewInt(1)), Time: end.Time},
		{Number: end.Number, Time: end.Time - 1},
	} {
		pools = newPool()
		worker.addTradingHistory(context.Background(), asOf, pools)
		if pools[0].Yield.Trading.Estimate != nil || pools[0].Yield.Trading.Status != "unavailable" {
			t.Fatal("future historical observation leaked into an older snapshot")
		}
	}
	// An explicitly failed recalculation cannot advertise the older cache entry
	// as the result of that failed attempt.
	pools = newPool()
	worker.addTradingHistory(context.Background(), end, pools)
	malformed := f.logs[0]
	malformed.Data = []byte{1}
	f.logs = []types.Log{malformed}
	worker.addWeETHFeeEstimate(context.Background(), end, 1, &pools[0])
	if pools[0].Yield.Trading.Status != "unavailable" || pools[0].Yield.Trading.Estimate == nil || pools[0].Yield.Trading.Estimate.EstimatedAPR != nil {
		t.Fatal("failed recomputation retained the cached success status")
	}
	scans = len(f.scans)
	f.changeAfterRead = true
	pools = newPool()
	worker.addTradingHistory(context.Background(), end, pools)
	if pools[0].Yield.Trading.Estimate != nil || len(pools[0].Yield.Trading.Reasons) != 1 || pools[0].Yield.Trading.Reasons[0] != "historical_fee_observation_block_unavailable_or_changed" || len(f.reads) != reads || len(f.scans) != scans {
		t.Fatal("orphaned observation became a yield or triggered recomputation")
	}
}
