package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"sort"
	"time"

	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"
)

type weETHHistoricalPoint struct {
	header *types.Header
	ref    weETHFeeReference
}

func weETHPointDTO(p weETHHistoricalPoint) dto.WeETHFeeSample {
	return dto.WeETHFeeSample{BlockNumber: p.header.Number.Uint64(), BlockHash: p.header.Hash(), Timestamp: p.header.Time, CapitalETH: p.ref.capital.String(), WeETHRate: p.ref.rates[1].String(), DynamicFeeFraction: p.ref.fee.String(), AdminFeeFraction: p.ref.admin.String(), LPSupply: decimal.NewFromBigInt(p.ref.lpSupply, -18).String()}
}

func newWeETHHistoricalEstimate() *dto.WeETHHistoricalFeeEstimate {
	return &dto.WeETHHistoricalFeeEstimate{
		Status: "unavailable", Model: "historical_lp_supply_replayed_swap_fee_return", Scope: "sampled_swap_fees_only",
		Samples: []dto.WeETHFeeSample{},
		Assumptions: []string{
			"at_most_17_base_samples_and_4_liquidity_anchor_samples",
			"linear_fee_quote_rates_and_capital_per_lp_between_samples",
			"lp_supply_replayed_in_block_log_order_and_reconciled_to_state",
			"dynamic_fee_quote_is_not_the_actual_per_swap_fee",
			"net_bought_amount_grossed_up_by_sampled_fee_quote",
			"lp_share_after_sampled_admin_fee",
			"sum_estimated_swap_fee_over_interpolated_pool_capital",
			"underlying_weeth_rate_growth_not_added_to_fee_return",
			"liquidity_operation_fee_income_excluded",
			"estimated_apy_assumes_reinvestment_and_repetition_of_observed_window",
			"estimate_not_confirmed_trading_apy_not_included_in_vault_apr",
		},
	}
}

// Cache only complete, validated reads, keyed by immutable block hash. Header
// reconciliation is still performed for every report before publishing results.
func (s *StakeDAOService) weETHFeeReferenceAt(ctx context.Context, header *types.Header) (weETHFeeReference, error) {
	if header == nil || header.Number == nil || !header.Number.IsUint64() {
		return weETHFeeReference{}, errors.New("historical_fee_header_unavailable")
	}
	key := header.Hash()
	if s.trading != nil {
		s.trading.mu.Lock()
		ref, found := s.trading.weETHReferences[key]
		s.trading.mu.Unlock()
		if found {
			return ref, nil
		}
	}
	ref, err := s.weETHFeeReference(ctx, header.Number)
	if err != nil {
		// Do not return upstream provider messages/URLs in diagnostic reasons.
		return weETHFeeReference{}, errors.New("historical_fee_state_unavailable_or_incompatible")
	}
	// eth_call is made by number. Do not poison an immutable-hash cache if
	// that number changed while the provider was reading its state.
	verified, err := s.client.HeaderByNumber(ctx, header.Number)
	if err != nil || verified == nil || verified.Number == nil || verified.Number.Cmp(header.Number) != 0 || verified.Hash() != key {
		return weETHFeeReference{}, errors.New("historical_fee_snapshot_changed_or_unavailable")
	}
	if s.trading != nil {
		s.trading.mu.Lock()
		defer s.trading.mu.Unlock()
		if s.trading.weETHReferences == nil {
			s.trading.weETHReferences = make(map[common.Hash]weETHFeeReference)
		}
		if _, exists := s.trading.weETHReferences[key]; !exists {
			if len(s.trading.weETHOrder) >= 128 {
				delete(s.trading.weETHReferences, s.trading.weETHOrder[0])
				s.trading.weETHOrder = s.trading.weETHOrder[1:]
			}
			s.trading.weETHReferences[key] = ref
			s.trading.weETHOrder = append(s.trading.weETHOrder, key)
		}
	}
	return ref, nil
}

func (s *StakeDAOService) addWeETHHistoricalEstimate(ctx context.Context, start, end *types.Header, days int, logs []types.Log, parsed abi.ABI, endRef weETHFeeReference, result *dto.WeETHHistoricalFeeEstimate) {
	s.addWeETHHistoricalEstimateWithLogs(ctx, start, end, days, logs, parsed, endRef, result, s.client)
}

func (s *StakeDAOService) addWeETHHistoricalEstimateWithLogs(ctx context.Context, start, end *types.Header, days int, logs []types.Log, parsed abi.ABI, endRef weETHFeeReference, result *dto.WeETHHistoricalFeeEstimate, logClient stakeDAORPC) {
	fail := func(reason string) {
		result.Reasons = []string{reason}
		if result.Liquidity != nil {
			result.Liquidity.Reasons = []string{reason}
		}
	}
	if start == nil || end == nil || start.Number == nil || end.Number == nil || !start.Number.IsUint64() || !end.Number.IsUint64() || start.Number.Cmp(end.Number) >= 0 || start.Time >= end.Time || (days != 1 && days != 7 && days != 30) {
		fail("invalid_historical_fee_window")
		return
	}
	from, through := start.Number.Uint64(), end.Number.Uint64()
	result.WindowDays, result.StartBlock, result.EndBlock = days, from, through
	result.StartBlockHash, result.EndBlockHash = start.Hash(), end.Hash()
	result.StartTimestamp, result.EndTimestamp = start.Time, end.Time
	span := through - from
	segments := min(uint64(16), uint64(days)*4, span)
	if budget, ok := s.client.(*sampleRPC); ok {
		// Worst case: interior headers + uncached references and their header
		// checks + final reconciliation.
		// Leave room for the caller's final source/snapshot checks. An optional
		// refinement must not exhaust the shared request budget and lose its JSON.
		budget.mu.Lock()
		remaining := budget.remaining
		budget.mu.Unlock()
		if remaining < int(4*(segments+1)) {
			fail("historical_fee_rpc_budget_insufficient")
			return
		}
	}
	points := make([]weETHHistoricalPoint, 0, segments+1)
	for i := uint64(0); i <= segments; i++ {
		if ctx.Err() != nil {
			fail("historical_fee_canceled")
			return
		}
		// Distribute rounding without overflowing even for a large block span.
		n := from + span/segments*i + span%segments*i/segments
		h := start
		ref := endRef
		var err error
		if i == segments {
			h = end
		} else {
			if i != 0 {
				h, err = s.client.HeaderByNumber(ctx, new(big.Int).SetUint64(n))
			}
			if err != nil || h == nil || h.Number == nil || !h.Number.IsUint64() || h.Number.Uint64() != n || h.Time < start.Time || h.Time >= end.Time {
				fail("historical_fee_header_unavailable")
				return
			}
			ref, err = s.weETHFeeReferenceAt(ctx, h)
			if err != nil {
				fail(err.Error())
				return
			}
		}
		if len(points) > 0 {
			if h.Time <= points[len(points)-1].header.Time {
				fail("non_monotonic_historical_fee_headers")
				return
			}
			gap := h.Time - points[len(points)-1].header.Time
			result.MaxSampleGapSeconds = max(result.MaxSampleGapSeconds, gap)
		}
		points = append(points, weETHHistoricalPoint{h, ref})
		result.Samples = append(result.Samples, weETHPointDTO(weETHHistoricalPoint{h, ref}))
		result.SampleCount = len(points)
	}
	result.Liquidity = &dto.WeETHLiquidityHistory{Status: "unavailable", Events: []dto.WeETHLiquidityEvent{}, BlockStates: []dto.WeETHLiquidityBlock{}}
	points, liquidity, err := s.addWeETHLiquidityPoints(ctx, logClient, points, result.Liquidity)
	if err != nil {
		result.Liquidity.Reasons = []string{err.Error()}
		fail(err.Error())
		return
	}
	result.Samples = nil
	result.MaxSampleGapSeconds = 0
	for i, p := range points {
		result.Samples = append(result.Samples, weETHPointDTO(p))
		if i > 0 {
			result.MaxSampleGapSeconds = max(result.MaxSampleGapSeconds, p.header.Time-points[i-1].header.Time)
		}
	}
	result.SampleCount = len(points)
	swaps, err := decodeCurveSwaps(logs, weETHFeePool, parsed.Events["TokenExchange"])
	if err != nil {
		fail("invalid_historical_swap_data")
		return
	}
	fees, feeReturn, err := historicalWeETHFeeReturnWithLiquidity(points, swaps, liquidity)
	if err != nil {
		fail(err.Error())
		return
	}
	// This includes samples served from the hash cache and rejects reorgs/lagging
	// providers before exposing any APR/APY, even for an empty swap window.
	for _, point := range points {
		verified, err := s.client.HeaderByNumber(ctx, point.header.Number)
		if err != nil || verified == nil || verified.Number == nil || verified.Number.Cmp(point.header.Number) != 0 || verified.Hash() != point.header.Hash() {
			fail("historical_fee_snapshot_changed_or_unavailable")
			return
		}
	}
	observed, ok := finiteFloat(feeReturn.Mul(decimal.NewFromInt(100)))
	if !ok {
		fail("invalid_historical_fee_return")
		return
	}
	seconds := end.Time - start.Time
	annualAPR, ok := finiteFloat(feeReturn.Mul(decimal.NewFromInt(31536000)).DivRound(decimal.NewFromInt(int64(seconds)), 36).Mul(decimal.NewFromInt(100)))
	returnFloat, _ := feeReturn.Float64()
	annualAPY := math.Expm1(math.Log1p(returnFloat)*31536000/float64(seconds)) * 100
	if !ok || math.IsNaN(annualAPY) || math.IsInf(annualAPY, 0) || annualAPY > 1e6 {
		fail("invalid_historical_fee_annualization")
		return
	}
	value := fees.String()
	result.EstimatedLPFeesETH, result.EstimatedAPR, result.EstimatedAPY, result.ObservedReturnPercent = &value, &annualAPR, &annualAPY, &observed
	result.Status = "estimate_available"
	result.Liquidity.Status = "verified"
}

func historicalWeETHFeeReturn(points []weETHHistoricalPoint, swaps []decodedCurveSwap) (decimal.Decimal, decimal.Decimal, error) {
	return historicalWeETHFeeReturnWithLiquidity(points, swaps, nil)
}

func historicalWeETHFeeReturnWithLiquidity(points []weETHHistoricalPoint, swaps []decodedCurveSwap, events []weETHLPEvent) (decimal.Decimal, decimal.Decimal, error) {
	zero := decimal.Zero
	if len(points) < 2 {
		return zero, zero, errors.New("insufficient_historical_fee_samples")
	}
	for i, p := range points {
		if p.header == nil || p.header.Number == nil || !p.header.Number.IsUint64() || p.ref.lpSupply == nil || p.ref.lpSupply.Sign() <= 0 || !p.ref.capital.IsPositive() || !p.ref.fee.IsPositive() || !p.ref.fee.LessThan(decimal.NewFromInt(1)) || p.ref.admin.IsNegative() || !p.ref.admin.LessThan(decimal.NewFromInt(1)) || !p.ref.rates[0].IsPositive() || !p.ref.rates[1].IsPositive() {
			return zero, zero, errors.New("invalid_historical_fee_sample")
		}
		if i > 0 && (p.header.Number.Cmp(points[i-1].header.Number) <= 0 || p.header.Time <= points[i-1].header.Time) {
			return zero, zero, errors.New("non_monotonic_historical_fee_samples")
		}
	}
	expected := new(big.Int).Set(points[0].ref.lpSupply)
	eventIndex := 0
	for _, p := range points {
		for eventIndex < len(events) && events[eventIndex].log.BlockNumber <= p.header.Number.Uint64() {
			e := events[eventIndex]
			if e.delta == nil || e.log.BlockNumber <= points[0].header.Number.Uint64() || e.log.BlockNumber > points[len(points)-1].header.Number.Uint64() {
				return zero, zero, errors.New("invalid_lp_supply_event")
			}
			expected.Add(expected, e.delta)
			eventIndex++
		}
		if expected.Cmp(p.ref.lpSupply) != 0 {
			return zero, zero, errors.New("lp_supply_reconciliation_failed")
		}
	}
	swaps = append([]decodedCurveSwap(nil), swaps...)
	sort.Slice(swaps, func(i, j int) bool { return poolLogBefore(swaps[i].Log, swaps[j].Log) })
	merged := make([]types.Log, 0, len(swaps)+len(events))
	for _, e := range events {
		merged = append(merged, e.log)
	}
	for _, sw := range swaps {
		merged = append(merged, sw.Log)
	}
	sort.Slice(merged, func(i, j int) bool { return poolLogBefore(merged[i], merged[j]) })
	for i := 1; i < len(merged); i++ {
		if merged[i].BlockNumber == merged[i-1].BlockNumber && (merged[i].Index == merged[i-1].Index || merged[i].TxIndex < merged[i-1].TxIndex) {
			return zero, zero, errors.New("conflicting_pool_event_order")
		}
	}
	activeSupply := new(big.Int).Set(points[0].ref.lpSupply)
	eventIndex = 0
	totalFees, totalReturn := zero, zero
	for _, swap := range swaps {
		b := swap.Log.BlockNumber
		if b <= points[0].header.Number.Uint64() || b > points[len(points)-1].header.Number.Uint64() || swap.Bought < 0 || swap.Bought > 1 || swap.Net == nil || swap.Net.Sign() <= 0 {
			return zero, zero, errors.New("historical_swap_outside_sample_window")
		}
		i := 1
		for points[i].header.Number.Uint64() < b {
			i++
		}
		left, right := points[i-1], points[i]
		for eventIndex < len(events) && poolLogBefore(events[eventIndex].log, swap.Log) {
			activeSupply.Add(activeSupply, events[eventIndex].delta)
			eventIndex++
		}
		if activeSupply.Sign() <= 0 {
			return zero, zero, errors.New("invalid_swap_lp_supply")
		}
		fraction := decimal.NewFromBigInt(new(big.Int).SetUint64(b-left.header.Number.Uint64()), 0).DivRound(decimal.NewFromBigInt(new(big.Int).Sub(right.header.Number, left.header.Number), 0), 36)
		lerp := func(a, z decimal.Decimal) decimal.Decimal { return a.Add(z.Sub(a).Mul(fraction)) }
		feeQuote := lerp(left.ref.fee, right.ref.fee)
		leftUnit := left.ref.capital.DivRound(decimal.NewFromBigInt(left.ref.lpSupply, -18), 36)
		rightUnit := right.ref.capital.DivRound(decimal.NewFromBigInt(right.ref.lpSupply, -18), 36)
		capital := lerp(leftUnit, rightUnit).Mul(decimal.NewFromBigInt(activeSupply, -18))
		rate := lerp(left.ref.rates[swap.Bought], right.ref.rates[swap.Bought])
		admin := lerp(left.ref.admin, right.ref.admin)
		fee := decimal.NewFromBigInt(swap.Net, -18).Mul(feeQuote).DivRound(decimal.NewFromInt(1).Sub(feeQuote), 36).Mul(decimal.NewFromInt(1).Sub(admin)).Mul(rate)
		totalFees = totalFees.Add(fee)
		totalReturn = totalReturn.Add(fee.DivRound(capital, 36))
	}
	return totalFees, totalReturn, nil
}

type weETHObservationKey struct {
	hash common.Hash
	days int
}

// Store immutable JSON so separate request DTOs cannot mutate a cached report.
// Only completed estimates enter this bounded, process-local cache. An optional
// FeeEstimateStore also persists complete results; raw swaps use their own stream.
// This is not a cache of a current APR/APY.
func (s *StakeDAOService) saveWeETHTradingEstimate(result *dto.WeETHHistoricalFeeEstimate) {
	if s.trading == nil || result == nil || result.Status != "estimate_available" || result.EstimatedAPR == nil || result.EstimatedAPY == nil || result.ObservedReturnPercent == nil || result.EstimatedLPFeesETH == nil || result.EndBlock <= result.StartBlock || result.EndTimestamp <= result.StartTimestamp || result.EndBlockHash == (common.Hash{}) || (result.WindowDays != 1 && result.WindowDays != 7 && result.WindowDays != 30) {
		return
	}
	data, err := json.Marshal(result)
	if err != nil {
		return
	}
	key := weETHObservationKey{result.EndBlockHash, result.WindowDays}
	s.trading.mu.Lock()
	defer s.trading.mu.Unlock()
	if s.trading.weETHEstimates == nil {
		s.trading.weETHEstimates = make(map[weETHObservationKey][]byte)
	}
	if _, exists := s.trading.weETHEstimates[key]; !exists {
		if len(s.trading.weETHEstimateOrder) >= 32 {
			delete(s.trading.weETHEstimates, s.trading.weETHEstimateOrder[0])
			s.trading.weETHEstimateOrder = s.trading.weETHEstimateOrder[1:]
		}
		s.trading.weETHEstimateOrder = append(s.trading.weETHEstimateOrder, key)
	}
	s.trading.weETHEstimates[key] = data
}

func (s *StakeDAOService) addCachedWeETHTradingEstimate(ctx context.Context, asOf *types.Header, pool *dto.StakeDAOPool) {
	pool.Yield.Trading.Source = "curve_historical_swap_fee_estimate_cache"
	pool.Yield.Trading.Scope = "historical_sampled_swap_fees_only"
	pool.Yield.Trading.Pool = &pool.AssetAddress
	pool.Yield.Trading.Reasons = []string{"historical_fee_estimate_not_cached"}
	if asOf == nil || asOf.Number == nil || !asOf.Number.IsUint64() {
		return
	}
	var selected *dto.WeETHHistoricalFeeEstimate
	s.trading.mu.Lock()
	// Bounded to 32 entries. Decoding also gives this request an independent DTO.
	for _, data := range s.trading.weETHEstimates {
		var result dto.WeETHHistoricalFeeEstimate
		if json.Unmarshal(data, &result) != nil || result.Status != "estimate_available" || result.EndBlock > asOf.Number.Uint64() || result.EndTimestamp > asOf.Time {
			continue
		}
		// Most recent historical observation; prefer the wider window on a tie.
		if selected == nil || result.EndBlock > selected.EndBlock || result.EndBlock == selected.EndBlock && result.WindowDays > selected.WindowDays {
			selected = &result
		}
	}
	s.trading.mu.Unlock()
	if s.trading.estimates != nil {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		record, err := s.trading.estimates.LatestFeeEstimate(readCtx, 1, weETHFeePool, weETHFeeGauge, asOf.Number.Uint64(), asOf.Time)
		cancel()
		if err != nil && selected == nil {
			reason := "fee_estimate_storage_unavailable"
			if errors.Is(err, ErrFeeEstimateSchema) {
				reason = ErrFeeEstimateSchema.Error()
			}
			pool.Yield.Trading.Reasons = []string{reason}
			return
		}
		if err == nil && record != nil {
			if record.Validate() != nil || record.Estimate.EndBlock > asOf.Number.Uint64() || record.Estimate.EndTimestamp > asOf.Time {
				if selected == nil {
					pool.Yield.Trading.Reasons = []string{"fee_estimate_cached_result_invalid"}
					return
				}
			} else if selected == nil || record.Estimate.EndBlock > selected.EndBlock || record.Estimate.EndBlock == selected.EndBlock && record.Estimate.WindowDays >= selected.WindowDays {
				copy := record.Estimate
				copy.Storage = &dto.FeeEstimateStorage{Backend: "postgres", Status: "loaded"}
				selected = &copy
			}
		}
	}
	if selected == nil {
		return
	}
	header, err := s.client.HeaderByNumber(ctx, new(big.Int).SetUint64(selected.EndBlock))
	if err != nil || header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != selected.EndBlock || header.Hash() != selected.EndBlockHash {
		pool.Yield.Trading.Reasons = []string{"historical_fee_observation_block_unavailable_or_changed"}
		return
	}
	s.saveWeETHTradingEstimate(selected)
	pool.Yield.Trading.Estimate = selected
	pool.Yield.Trading.Status = "historical_estimate_available"
	pool.Yield.Trading.WindowDays = &selected.WindowDays
	pool.Yield.Trading.Reasons = nil
}
