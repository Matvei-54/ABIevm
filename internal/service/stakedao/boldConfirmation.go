package stakedao

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/shopspring/decimal"
)

const boldConfirmedSource = "curve_ema_confirmed"
const boldConfirmationBudget = 30 * time.Second
const boldConfirmationRPCBudget = 320
const boldConfirmationMaxLogBlocks = 64

var boldUSDC = common.HexToAddress("0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48")
var boldV3Pool = common.HexToAddress("0x1e4dbb639ebbf725fd243a6190df5440ee38740e")
var boldV3Factory = common.HexToAddress("0x1F98431c8aD98523631AE4a59f267346ea31F984")
var boldV3Quoter = common.HexToAddress("0x61fFE014bA17989E743c5F6cB21bF9697530B21e")
var boldFeedRegistry = common.HexToAddress("0x47Fb2585D2C56Fe188D0E6ec628a38b74fCeeeDf")

func boldConfirmationPolicy() dto.BOLDConfirmationPolicy {
	return dto.BOLDConfirmationPolicy{Version: 1, Samples: 31, BlockStep: 4, MinWindowSeconds: 1200, MaxWindowSeconds: 1800,
		MaxSampleGapSeconds: 120, MaxDeviationPercent: "0.5", VolumeLookbackSeconds: 7200, MinimumVolumeUSDC: "1000",
		RequiredActivityBuckets: 3, MaxLastSwapAgeSeconds: 300, DepthProbeUSDC: "1000", MaxDepthLossPercent: "0.5",
		MinimumCurveSideUSD: "100000", QuoteTTLSeconds: 300}
}

// Every operation is an eth_call/header/log read. QuoterV2 simulations do not
// send a transaction, approve tokens, or change observationCardinalityNext.
const boldConfirmationABI = `[
{"type":"function","name":"coins","inputs":[{"type":"uint256"}],"outputs":[{"type":"address"}]},
{"type":"function","name":"N_COINS","inputs":[],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"stored_rates","inputs":[],"outputs":[{"type":"uint256[]"}]},
{"type":"function","name":"balances","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"decimals","inputs":[],"outputs":[{"type":"uint8"}]},
{"type":"function","name":"ma_last_time","inputs":[],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"ma_exp_time","inputs":[],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"price_oracle","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"getPool","inputs":[{"type":"address"},{"type":"address"},{"type":"uint24"}],"outputs":[{"type":"address"}]},
{"type":"function","name":"factory","inputs":[],"outputs":[{"type":"address"}]},
{"type":"function","name":"token0","inputs":[],"outputs":[{"type":"address"}]},
{"type":"function","name":"token1","inputs":[],"outputs":[{"type":"address"}]},
{"type":"function","name":"fee","inputs":[],"outputs":[{"type":"uint24"}]},
{"type":"function","name":"liquidity","inputs":[],"outputs":[{"type":"uint128"}]},
{"type":"function","name":"slot0","inputs":[],"outputs":[{"type":"uint160"},{"type":"int24"},{"type":"uint16"},{"type":"uint16"},{"type":"uint16"},{"type":"uint8"},{"type":"bool"}]},
{"type":"function","name":"getFeed","inputs":[{"type":"address"},{"type":"address"}],"outputs":[{"type":"address"}]},
{"type":"function","name":"latestRoundData","inputs":[],"outputs":[{"type":"uint80"},{"type":"int256"},{"type":"uint256"},{"type":"uint256"},{"type":"uint80"}]},
{"type":"function","name":"quoteExactInputSingle","inputs":[{"name":"params","type":"tuple","components":[{"name":"tokenIn","type":"address"},{"name":"tokenOut","type":"address"},{"name":"amountIn","type":"uint256"},{"name":"fee","type":"uint24"},{"name":"sqrtPriceLimitX96","type":"uint160"}]}],"outputs":[{"type":"uint256"},{"type":"uint160"},{"type":"uint32"},{"type":"uint256"}]},
{"type":"event","name":"Swap","anonymous":false,"inputs":[{"name":"sender","type":"address","indexed":true},{"name":"recipient","type":"address","indexed":true},{"name":"amount0","type":"int256","indexed":false},{"name":"amount1","type":"int256","indexed":false},{"name":"sqrtPriceX96","type":"uint160","indexed":false},{"name":"liquidity","type":"uint128","indexed":false},{"name":"tick","type":"int24","indexed":false}]}
]`

var boldConfirmationMethods = func() abi.ABI {
	a, err := abi.JSON(strings.NewReader(boldConfirmationABI))
	if err != nil {
		panic(err)
	}
	return a
}()

type boldConfirmationResult struct {
	d     dto.BOLDConfirmation
	quote prices.Quote
}

type boldConfirmationFailure struct {
	reason    string
	retryable bool
	contract  common.Address
	method    string
	block     uint64
	http      int
	code      *int
}

func (e *boldConfirmationFailure) Error() string { return e.reason }
func boldReject(reason string) error             { return &boldConfirmationFailure{reason: reason} }

type boldConfirmationReader struct {
	ctx     context.Context
	client  stakeDAORPC
	end     *types.Header
	d       *dto.BOLDConfirmation
	used    atomic.Int64
	mu      sync.Mutex
	headers map[uint64]*types.Header
}

func (r *boldConfirmationReader) reserve() error {
	if r.ctx.Err() != nil {
		return &boldConfirmationFailure{reason: "confirmation_deadline", retryable: true}
	}
	if r.used.Add(1) > boldConfirmationRPCBudget {
		return boldReject("confirmation_rpc_budget_exhausted")
	}
	return nil
}

func boldRPCFailure(err error, target common.Address, method string, block uint64) error {
	e := &boldConfirmationFailure{reason: "rpc_read_failed", retryable: true, contract: target, method: method, block: block}
	var h rpc.HTTPError
	var c rpc.Error
	var n net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		e.reason = "confirmation_deadline"
	case errors.As(err, &h):
		e.reason, e.http = "rpc_http_error", h.StatusCode
		e.retryable = h.StatusCode == 429 || h.StatusCode >= 500
	case errors.As(err, &c):
		v := c.ErrorCode()
		e.code = &v
		e.reason = "rpc_error"
		if v == 3 {
			e.reason, e.retryable = "contract_revert", false
		}
	case errors.As(err, &n):
		e.reason = "rpc_transport_error"
	}
	return e
}

func (r *boldConfirmationReader) call(target common.Address, block uint64, method string, args ...any) ([]any, error) {
	if err := r.reserve(); err != nil {
		return nil, err
	}
	data, err := boldConfirmationMethods.Pack(method, args...)
	if err != nil {
		return nil, boldReject("confirmation_abi_invalid")
	}
	msg := ethereum.CallMsg{To: &target, Data: data}
	if method == "quoteExactInputSingle" {
		msg.Gas = 500000
	}
	raw, err := r.client.CallContract(r.ctx, msg, new(big.Int).SetUint64(block))
	if err != nil {
		return nil, boldRPCFailure(err, target, method, block)
	}
	v, err := boldConfirmationMethods.Unpack(method, raw)
	if err != nil {
		return nil, &boldConfirmationFailure{reason: "invalid_abi_data", contract: target, method: method, block: block}
	}
	return v, nil
}
func (r *boldConfirmationReader) uint(target common.Address, block uint64, method string, args ...any) (*big.Int, error) {
	v, err := r.call(target, block, method, args...)
	if err != nil {
		return nil, err
	}
	if len(v) == 1 {
		switch n := v[0].(type) {
		case *big.Int:
			if n != nil && n.Sign() >= 0 && n.BitLen() <= 256 {
				return new(big.Int).Set(n), nil
			}
		case uint8:
			return new(big.Int).SetUint64(uint64(n)), nil
		}
	}
	return nil, boldReject("invalid_unsigned_value")
}
func (r *boldConfirmationReader) address(target common.Address, method string, args ...any) (common.Address, error) {
	v, err := r.call(target, r.end.Number.Uint64(), method, args...)
	if err != nil {
		return common.Address{}, err
	}
	if len(v) == 1 {
		if a, ok := v[0].(common.Address); ok && a != (common.Address{}) {
			return a, nil
		}
	}
	return common.Address{}, boldReject("invalid_address_value")
}
func (r *boldConfirmationReader) freshHeader(block uint64) (*types.Header, error) {
	if err := r.reserve(); err != nil {
		return nil, err
	}
	h, err := r.client.HeaderByNumber(r.ctx, new(big.Int).SetUint64(block))
	if err != nil {
		return nil, boldRPCFailure(err, common.Address{}, "eth_getBlockByNumber", block)
	}
	if h == nil || h.Number == nil || !h.Number.IsUint64() || h.Number.Uint64() != block || h.Time == 0 || h.Time > r.end.Time {
		return nil, boldReject("historical_header_invalid")
	}
	return types.CopyHeader(h), nil
}
func (r *boldConfirmationReader) header(block uint64) (*types.Header, error) {
	r.mu.Lock()
	h := r.headers[block]
	r.mu.Unlock()
	if h != nil {
		return h, nil
	}
	h, err := r.freshHeader(block)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	old := r.headers[block]
	if old != nil && old.Hash() != h.Hash() {
		r.mu.Unlock()
		return nil, boldReject("historical_snapshot_changed")
	}
	r.headers[block] = h
	r.mu.Unlock()
	return h, nil
}

// At most four parallel reads; all goroutines are joined before returning.
func boldParallel(ctx context.Context, n int, fn func(int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failure error
	for i := 0; i < min(4, n); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				if ctx.Err() != nil {
					continue
				}
				if err := fn(index); err != nil {
					mu.Lock()
					if failure == nil {
						failure = err
						cancel()
					}
					mu.Unlock()
				}
			}
		}()
	}
	for i := 0; i < n; i++ {
		select {
		case jobs <- i:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()
	if failure != nil {
		return failure
	}
	return ctx.Err()
}

func (r *boldConfirmationReader) curve() (decimal.Decimal, error) {
	b := r.end.Number.Uint64()
	for i, want := range []common.Address{boldRouteToken, boldUSDC} {
		a, err := r.address(boldYieldAsset, "coins", big.NewInt(int64(i)))
		if err != nil {
			return decimal.Zero, err
		}
		if a != want {
			return decimal.Zero, boldReject("curve_coin_identity_mismatch")
		}
	}
	n, err := r.uint(boldYieldAsset, b, "N_COINS")
	if err != nil {
		return decimal.Zero, err
	}
	if n.Cmp(big.NewInt(2)) != 0 {
		return decimal.Zero, boldReject("curve_coin_count_invalid")
	}
	for i, a := range []common.Address{boldRouteToken, boldUSDC} {
		d, err := r.uint(a, b, "decimals")
		if err != nil {
			return decimal.Zero, err
		}
		want := uint64(18)
		if i == 1 {
			want = 6
		}
		if !d.IsUint64() || d.Uint64() != want {
			return decimal.Zero, boldReject("token_decimals_mismatch")
		}
	}
	v, err := r.call(boldYieldAsset, b, "stored_rates")
	if err != nil {
		return decimal.Zero, err
	}
	if len(v) != 1 {
		return decimal.Zero, boldReject("curve_normalization_invalid")
	}
	rates, ok := v[0].([]*big.Int)
	if !ok || len(rates) != 2 || rates[0] == nil || rates[1] == nil || rates[0].Cmp(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)) != 0 || rates[1].Cmp(new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)) != 0 {
		return decimal.Zero, boldReject("curve_dynamic_rates_unsupported")
	}
	packed, err := r.uint(boldYieldAsset, b, "ma_last_time")
	if err != nil {
		return decimal.Zero, err
	}
	mask := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
	observed := new(big.Int).And(packed, mask)
	if !observed.IsUint64() || observed.Sign() == 0 || observed.Uint64() > r.end.Time {
		return decimal.Zero, boldReject("curve_timestamp_invalid")
	}
	t := observed.Uint64()
	age := r.end.Time - t
	r.d.CurveObservationTimestamp = &t
	r.d.CurveObservationAgeSeconds = &age
	if age < 7200 {
		return decimal.Zero, boldReject("curve_confirmation_not_required")
	}
	window, err := r.uint(boldYieldAsset, b, "ma_exp_time")
	if err != nil {
		return decimal.Zero, err
	}
	if !window.IsUint64() || window.Uint64() < 300 || window.Uint64() > 86400 {
		return decimal.Zero, boldReject("curve_window_invalid")
	}
	ema, err := r.uint(boldYieldAsset, b, "price_oracle", big.NewInt(0))
	if err != nil {
		return decimal.Zero, err
	}
	if ema.Sign() <= 0 {
		return decimal.Zero, boldReject("curve_ema_non_positive")
	}
	raw := ema.String()
	r.d.CurveEMARaw = &raw
	price := decimal.NewFromInt(1).DivRound(decimal.NewFromBigInt(ema, -18), 48)
	s := price.String()
	r.d.CurveUSDCPerBOLD = &s
	return price, nil
}

func (r *boldConfirmationReader) anchor() (prices.Quote, error) {
	b := r.end.Number.Uint64()
	feed, err := r.address(boldFeedRegistry, "getFeed", boldUSDC, common.BigToAddress(big.NewInt(840)))
	if err != nil {
		return prices.Quote{}, err
	}
	r.d.USDFeed = feed
	d, err := r.uint(feed, b, "decimals")
	if err != nil {
		return prices.Quote{}, err
	}
	if !d.IsUint64() || d.Uint64() > 18 {
		return prices.Quote{}, boldReject("usd_feed_decimals_invalid")
	}
	v, err := r.call(feed, b, "latestRoundData")
	if err != nil {
		return prices.Quote{}, err
	}
	if len(v) != 5 {
		return prices.Quote{}, boldReject("usd_feed_round_invalid")
	}
	a := make([]*big.Int, 5)
	for i := range a {
		a[i], _ = v[i].(*big.Int)
		if a[i] == nil {
			return prices.Quote{}, boldReject("usd_feed_round_invalid")
		}
	}
	if a[0].Sign() <= 0 || a[1].Sign() <= 0 || a[4].Cmp(a[0]) < 0 || !a[2].IsUint64() || a[2].Sign() <= 0 || !a[3].IsUint64() || a[3].Sign() <= 0 || a[2].Cmp(a[3]) > 0 || a[3].Uint64() > r.end.Time || r.end.Time-a[3].Uint64() >= 90000 {
		return prices.Quote{}, boldReject("usd_feed_round_invalid_or_stale")
	}
	updated := a[3].Uint64()
	r.d.USDFeedUpdatedAt = &updated
	usd := decimal.NewFromBigInt(a[1], -int32(d.Uint64()))
	s := usd.String()
	r.d.USDCUSD = &s
	return prices.Quote{USD: usd, UpdatedAt: time.Unix(int64(r.end.Time), 0), ValidUntil: time.Unix(int64(updated+90000), 0), Source: "chainlink_usd", SourceContract: feed, BlockNumber: b}, nil
}

func (r *boldConfirmationReader) identity() error {
	a, err := r.address(boldV3Factory, "getPool", boldRouteToken, boldUSDC, big.NewInt(500))
	if err != nil {
		return err
	}
	if a != boldV3Pool {
		return boldReject("uniswap_factory_pool_mismatch")
	}
	for _, v := range []struct {
		method string
		want   common.Address
	}{{"factory", boldV3Factory}, {"token0", boldRouteToken}, {"token1", boldUSDC}} {
		a, err := r.address(boldV3Pool, v.method)
		if err != nil {
			return err
		}
		if a != v.want {
			return boldReject("uniswap_pool_identity_mismatch")
		}
	}
	f, err := r.uint(boldV3Pool, r.end.Number.Uint64(), "fee")
	if err != nil {
		return err
	}
	if f.Cmp(big.NewInt(500)) != 0 {
		return boldReject("uniswap_fee_mismatch")
	}
	return nil
}

func boldPriceFromSqrt(s *big.Int) decimal.Decimal {
	return decimal.NewFromBigInt(new(big.Int).Mul(s, s), 12).DivRound(decimal.NewFromBigInt(new(big.Int).Lsh(big.NewInt(1), 192), 0), 48)
}

func (r *boldConfirmationReader) sample(block uint64) (dto.BOLDConfirmationSample, error) {
	var out dto.BOLDConfirmationSample
	h, err := r.header(block)
	if err != nil {
		return out, err
	}
	v, err := r.call(boldV3Pool, block, "slot0")
	if err != nil {
		return out, err
	}
	if len(v) != 7 {
		return out, boldReject("uniswap_slot0_invalid")
	}
	s, ok := v[0].(*big.Int)
	tick, tok := v[1].(*big.Int)
	unlocked, uok := v[6].(bool)
	if !ok || s == nil || s.Sign() <= 0 || s.BitLen() > 160 || !tok || tick == nil || !tick.IsInt64() || tick.Int64() < -887272 || tick.Int64() > 887272 || !uok || !unlocked {
		return out, boldReject("uniswap_slot0_invalid")
	}
	l, err := r.uint(boldV3Pool, block, "liquidity")
	if err != nil {
		return out, err
	}
	if l.Sign() <= 0 || l.BitLen() > 128 {
		return out, boldReject("uniswap_active_liquidity_zero")
	}
	price := boldPriceFromSqrt(s)
	if !price.IsPositive() {
		return out, boldReject("uniswap_price_invalid")
	}
	return dto.BOLDConfirmationSample{BlockNumber: block, BlockHash: h.Hash(), Timestamp: h.Time, SqrtPriceX96: s.String(), ActiveLiquidityRaw: l.String(), USDCPerBOLD: price.String()}, nil
}

func (r *boldConfirmationReader) median() (decimal.Decimal, error) {
	p := r.d.Policy
	b := r.end.Number.Uint64()
	span := uint64(p.Samples-1) * p.BlockStep
	if b <= span {
		return decimal.Zero, boldReject("insufficient_sample_blocks")
	}
	r.d.Samples = make([]dto.BOLDConfirmationSample, p.Samples)
	err := boldParallel(r.ctx, p.Samples, func(i int) error {
		s, err := r.sample(b - span + uint64(i)*p.BlockStep)
		if err == nil {
			r.d.Samples[i] = s
		}
		return err
	})
	if err != nil {
		return decimal.Zero, err
	}
	first := r.d.Samples[0]
	r.d.WindowStartBlock, r.d.WindowStartTimestamp = first.BlockNumber, first.Timestamp
	if first.Timestamp >= r.end.Time {
		return decimal.Zero, boldReject("sample_timestamps_invalid")
	}
	r.d.WindowSeconds = r.end.Time - first.Timestamp
	if r.d.WindowSeconds < p.MinWindowSeconds || r.d.WindowSeconds > p.MaxWindowSeconds {
		return decimal.Zero, boldReject("sample_window_outside_bounds")
	}
	prices := make([]decimal.Decimal, p.Samples)
	for i, s := range r.d.Samples {
		if i > 0 && (s.Timestamp <= r.d.Samples[i-1].Timestamp || s.Timestamp-r.d.Samples[i-1].Timestamp > p.MaxSampleGapSeconds) {
			return decimal.Zero, boldReject("sample_timestamps_invalid")
		}
		prices[i] = decimal.RequireFromString(s.USDCPerBOLD)
	}
	sort.Slice(prices, func(i, j int) bool { return prices[i].LessThan(prices[j]) })
	m := prices[len(prices)/2]
	value := m.String()
	r.d.MedianUSDCPerBOLD = &value
	endPrice := decimal.RequireFromString(r.d.Samples[len(r.d.Samples)-1].USDCPerBOLD)
	if boldDeviation(endPrice, m).GreaterThan(decimal.RequireFromString(p.MaxDeviationPercent)) {
		return decimal.Zero, boldReject("uniswap_current_price_diverges_from_median")
	}
	return m, nil
}

func boldDeviation(a, b decimal.Decimal) decimal.Decimal {
	return a.Sub(b).Abs().Mul(decimal.NewFromInt(100)).DivRound(b, 36)
}

func (r *boldConfirmationReader) logs(from, to uint64) ([]types.Log, error) {
	var result []types.Log
	chunk := uint64(100)
	for start := from; start <= to; {
		end := min(to, start+chunk-1)
		if err := r.reserve(); err != nil {
			return nil, err
		}
		logs, err := r.client.FilterLogs(r.ctx, ethereum.FilterQuery{Addresses: []common.Address{boldV3Pool}, Topics: [][]common.Hash{{boldConfirmationMethods.Events["Swap"].ID}}, FromBlock: new(big.Int).SetUint64(start), ToBlock: new(big.Int).SetUint64(end)})
		if err != nil {
			var h rpc.HTTPError
			text := strings.ToLower(err.Error())
			limit := errors.As(err, &h) && h.StatusCode == 400 || strings.Contains(text, "block range") || strings.Contains(text, "range limit") || strings.Contains(text, "too many results")
			if limit && chunk > 10 {
				chunk = 10
				continue
			}
			return nil, boldRPCFailure(err, boldV3Pool, "eth_getLogs", start)
		}
		if len(result)+len(logs) > 5000 {
			return nil, boldReject("swap_log_limit_exceeded")
		}
		for _, v := range logs {
			if v.BlockNumber < start || v.BlockNumber > end {
				return nil, boldReject("swap_log_outside_requested_range")
			}
		}
		result = append(result, logs...)
		if end == to {
			break
		}
		start = end + 1
	}
	return result, nil
}

func (r *boldConfirmationReader) activity() error {
	b := r.end.Number.Uint64()
	if b <= 600 || r.end.Time <= r.d.Policy.VolumeLookbackSeconds {
		return boldReject("insufficient_volume_history")
	}
	start, err := r.header(b - 600)
	if err != nil {
		return err
	}
	cutoff := r.end.Time - r.d.Policy.VolumeLookbackSeconds
	if start.Time > cutoff {
		return boldReject("volume_history_not_covered")
	}
	logs, err := r.logs(b-600, b)
	if err != nil {
		return err
	}
	blocks := map[uint64]bool{}
	for _, log := range logs {
		blocks[log.BlockNumber] = true
	}
	if len(blocks) > boldConfirmationMaxLogBlocks {
		return boldReject("swap_block_limit_exceeded")
	}
	list := make([]uint64, 0, len(blocks))
	for n := range blocks {
		list = append(list, n)
	}
	if err := boldParallel(r.ctx, len(list), func(i int) error { _, err := r.header(list[i]); return err }); err != nil {
		return err
	}
	seen := map[string]types.Log{}
	activeBlocks := map[uint64]bool{}
	volume, windowVolume := decimal.Zero, decimal.Zero
	r.d.ActivityBuckets = make([]int, r.d.Policy.RequiredActivityBuckets)
	last := uint64(0)
	for _, log := range logs {
		if log.Removed || log.Address != boldV3Pool || len(log.Topics) != 3 || log.Topics[0] != boldConfirmationMethods.Events["Swap"].ID || log.TxHash == (common.Hash{}) || log.BlockHash == (common.Hash{}) {
			return boldReject("swap_log_invalid")
		}
		key := fmt.Sprintf("%s:%s:%d", log.BlockHash.Hex(), log.TxHash.Hex(), log.Index)
		if old, ok := seen[key]; ok {
			if old.BlockNumber != log.BlockNumber || string(old.Data) != string(log.Data) || old.Topics[1] != log.Topics[1] || old.Topics[2] != log.Topics[2] {
				return boldReject("conflicting_duplicate_swap_log")
			}
			continue
		}
		seen[key] = log
		h, err := r.header(log.BlockNumber)
		if err != nil {
			return err
		}
		if h.Hash() != log.BlockHash {
			return boldReject("swap_block_hash_mismatch")
		}
		v, err := boldConfirmationMethods.Events["Swap"].Inputs.NonIndexed().Unpack(log.Data)
		if err != nil || len(v) != 5 {
			return boldReject("swap_log_data_invalid")
		}
		a0, ok0 := v[0].(*big.Int)
		a1, ok1 := v[1].(*big.Int)
		sqrt, ok2 := v[2].(*big.Int)
		liq, ok3 := v[3].(*big.Int)
		tick, ok4 := v[4].(*big.Int)
		if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 || a0 == nil || a1 == nil || sqrt == nil || liq == nil || tick == nil || a0.Sign()*a1.Sign() != -1 || sqrt.Sign() <= 0 || sqrt.BitLen() > 160 || liq.Sign() < 0 || liq.BitLen() > 128 || !tick.IsInt64() || tick.Int64() < -887272 || tick.Int64() > 887272 {
			return boldReject("swap_log_data_invalid")
		}
		if h.Time < cutoff {
			continue
		}
		amount := decimal.NewFromBigInt(new(big.Int).Abs(a1), -6)
		volume = volume.Add(amount)
		r.d.Swaps++
		if h.Time > last {
			last = h.Time
		}
		if h.Time >= r.d.WindowStartTimestamp {
			windowVolume = windowVolume.Add(amount)
			activeBlocks[log.BlockNumber] = true
			bucket := int((h.Time - r.d.WindowStartTimestamp) * uint64(len(r.d.ActivityBuckets)) / r.d.WindowSeconds)
			if bucket >= len(r.d.ActivityBuckets) {
				bucket = len(r.d.ActivityBuckets) - 1
			}
			r.d.ActivityBuckets[bucket]++
		}
	}
	r.d.VolumeUSDC, r.d.WindowVolumeUSDC, r.d.WindowSwapBlocks = volume.String(), windowVolume.String(), len(activeBlocks)
	if last > 0 {
		r.d.LastSwapTimestamp = &last
	}
	if volume.LessThan(decimal.RequireFromString(r.d.Policy.MinimumVolumeUSDC)) {
		return boldReject("uniswap_volume_below_minimum")
	}
	if last == 0 || r.end.Time-last > r.d.Policy.MaxLastSwapAgeSeconds {
		return boldReject("uniswap_recent_swap_required")
	}
	if len(activeBlocks) < len(r.d.ActivityBuckets) {
		return boldReject("uniswap_window_activity_insufficient")
	}
	for _, n := range r.d.ActivityBuckets {
		if n == 0 {
			return boldReject("uniswap_window_activity_not_distributed")
		}
	}
	return nil
}

type boldQuoteParams struct {
	TokenIn           common.Address
	TokenOut          common.Address
	AmountIn          *big.Int
	Fee               *big.Int
	SqrtPriceLimitX96 *big.Int
}

func (r *boldConfirmationReader) depth() error {
	spot := decimal.RequireFromString(r.d.Samples[len(r.d.Samples)-1].USDCPerBOLD)
	probe := decimal.RequireFromString(r.d.Policy.DepthProbeUSDC)
	for _, buy := range []bool{true, false} {
		in, out := boldUSDC, boldRouteToken
		amount := probe.Shift(6).BigInt()
		ideal := probe.DivRound(spot, 48)
		shift := int32(-18)
		if !buy {
			in, out = boldRouteToken, boldUSDC
			amount = probe.DivRound(spot, 48).Shift(18).BigInt()
			ideal = decimal.NewFromBigInt(amount, -18).Mul(spot)
			shift = -6
		}
		v, err := r.call(boldV3Quoter, r.end.Number.Uint64(), "quoteExactInputSingle", boldQuoteParams{in, out, amount, big.NewInt(500), big.NewInt(0)})
		if err != nil {
			return err
		}
		if len(v) != 4 {
			return boldReject("quoter_output_invalid")
		}
		n, ok := v[0].(*big.Int)
		s, ok2 := v[1].(*big.Int)
		if !ok || !ok2 || n == nil || s == nil || n.Sign() <= 0 || s.Sign() <= 0 || s.BitLen() > 160 {
			return boldReject("quoter_output_invalid")
		}
		loss := boldDeviation(decimal.NewFromBigInt(n, shift), ideal)
		r.d.Depth = append(r.d.Depth, dto.BOLDConfirmationDepth{TokenIn: in, AmountInRaw: amount.String(), AmountOutRaw: n.String(), DeviationPercent: loss.String()})
		if loss.GreaterThan(decimal.RequireFromString(r.d.Policy.MaxDepthLossPercent)) {
			return boldReject("uniswap_depth_insufficient")
		}
	}
	return nil
}

func (r *boldConfirmationReader) verifyHeaders() error {
	r.mu.Lock()
	list := make([]*types.Header, 0, len(r.headers))
	for _, h := range r.headers {
		list = append(list, h)
	}
	r.mu.Unlock()
	return boldParallel(r.ctx, len(list), func(i int) error {
		h, err := r.freshHeader(list[i].Number.Uint64())
		if err != nil {
			return err
		}
		if h.Hash() != list[i].Hash() {
			return boldReject("historical_snapshot_changed")
		}
		return nil
	})
}

// A confirmed quote is evaluated at the end block and has its own five-minute
// deadline. The OLD Curve observation timestamp remains in the evidence.
func (s *StakeDAOService) readBOLDConfirmation(ctx context.Context, end *types.Header) (result *boldConfirmationResult) {
	d := dto.BOLDConfirmation{Status: "unavailable", Source: boldConfirmedSource, ConfirmationMethod: "sampled_historical_spot_median_not_twap", Policy: boldConfirmationPolicy(),
		ReadAt: time.Now().UTC(), CurvePool: boldYieldAsset, UniswapPool: boldV3Pool, Factory: boldV3Factory, Quoter: boldV3Quoter, VolumeUSDC: "0", WindowVolumeUSDC: "0"}
	result = &boldConfirmationResult{d: d}
	r := &boldConfirmationReader{ctx: ctx, client: s.client, end: end, d: &result.d, headers: make(map[uint64]*types.Header)}
	defer func() {
		result.d.RPCAttempts = r.used.Load()
		actual := result.d.Samples[:0]
		for _, sample := range result.d.Samples {
			if sample.BlockNumber != 0 {
				actual = append(actual, sample)
			}
		}
		result.d.Samples = actual
	}()
	fail := func(err error) *boldConfirmationResult {
		var e *boldConfirmationFailure
		if errors.As(err, &e) {
			result.d.Reason, result.d.Retryable = e.reason, e.retryable
			result.d.FailedContract, result.d.FailedMethod, result.d.FailedBlock = e.contract, e.method, e.block
			result.d.HTTPStatus, result.d.RPCCode = e.http, e.code
		} else {
			result.d.Reason = "confirmation_unavailable"
		}
		return result
	}
	if s.chainID != 1 || end == nil || end.Number == nil || !end.Number.IsUint64() || end.Number.Sign() <= 0 || end.Time == 0 || end.Time > uint64(time.Now().Add(time.Minute).Unix()) {
		return fail(boldReject("confirmation_snapshot_invalid"))
	}
	result.d.BlockNumber, result.d.BlockTimestamp, result.d.BlockHash = end.Number.Uint64(), end.Time, end.Hash()
	r.headers[end.Number.Uint64()] = types.CopyHeader(end)
	curve, err := r.curve()
	if err != nil {
		return fail(err)
	}
	anchor, err := r.anchor()
	if err != nil {
		return fail(err)
	}
	for i := 0; i < 2; i++ {
		balance, err := r.uint(boldYieldAsset, end.Number.Uint64(), "balances", big.NewInt(int64(i)))
		if err != nil {
			return fail(err)
		}
		shift := int32(-18)
		usd := curve.Mul(anchor.USD)
		if i == 1 {
			shift = -6
			usd = anchor.USD
		}
		if decimal.NewFromBigInt(balance, shift).Mul(usd).LessThan(decimal.RequireFromString(result.d.Policy.MinimumCurveSideUSD)) {
			return fail(boldReject("curve_liquidity_below_minimum"))
		}
	}
	if err := r.identity(); err != nil {
		return fail(err)
	}
	median, err := r.median()
	if err != nil {
		return fail(err)
	}
	diff := boldDeviation(curve, median)
	st := diff.String()
	result.d.DeviationPercent = &st
	if diff.GreaterThan(decimal.RequireFromString(result.d.Policy.MaxDeviationPercent)) {
		return fail(boldReject("curve_uniswap_prices_diverge"))
	}
	if err := r.activity(); err != nil {
		return fail(err)
	}
	if err := r.depth(); err != nil {
		return fail(err)
	}
	if err := r.verifyHeaders(); err != nil {
		return fail(err)
	}
	deadline := time.Unix(int64(end.Time+result.d.Policy.QuoteTTLSeconds), 0)
	if anchor.ValidUntil.Before(deadline) {
		deadline = anchor.ValidUntil
	}
	usd := curve.Mul(anchor.USD)
	value := usd.String()
	result.d.USD, result.d.ValidUntil = &value, &deadline
	result.quote = prices.Quote{USD: usd, Source: boldConfirmedSource, SourceContract: boldYieldAsset, BlockNumber: end.Number.Uint64(), UpdatedAt: time.Unix(int64(end.Time), 0), ValidUntil: deadline, Components: []common.Address{boldUSDC}}
	result.d.Status = "confirmed"
	return result
}

// Only the opt-in manual calculation can install this source into its private
// cache. Immutable evidence is cached with the quote before queue progress;
// every subsequent request still verifies the prepared block hash first.
func (s *StakeDAOService) applyBOLDConfirmation(ctx context.Context, e *calculation, tasks []dto.StakeDAOCalculationTask) *boldConfirmationResult {
	if s.chainID != 1 || !needsBOLDPriceDiagnostic(e.raw.Pools, tasks) && e.boldConfirmation == nil {
		return nil
	}
	if e.boldConfirmation != nil && (!e.boldConfirmation.d.Retryable || e.boldConfirmationAttempts >= calculationMaxAttempts) {
		copy := *e.boldConfirmation
		copy.d.CacheHit = true
		if copy.d.Status == "confirmed" && !validStakeDAOQuoteFor(prices.TokenKey{ChainID: 1, Address: boldRouteToken}, copy.quote, e.prices.now()) {
			copy.d.Status, copy.d.Reason, copy.d.USD = "unavailable", "confirmation_quote_expired_restart_prepare", nil
		}
		return &copy
	}
	if p := progressFrom(ctx); p != nil {
		p.setStage("bold_confirmation")
	}
	readCtx, cancel, _ := loadStageContext(ctx, boldConfirmationBudget, 15*time.Second)
	result := s.readBOLDConfirmation(readCtx, e.header)
	cancel()
	e.boldConfirmationAttempts++
	result.d.Attempt = e.boldConfirmationAttempts
	if result.d.Status == "confirmed" {
		key := prices.TokenKey{ChainID: 1, Address: boldRouteToken}
		if !validStakeDAOQuoteFor(key, result.quote, e.prices.now()) {
			result.d.Status, result.d.Reason, result.d.USD = "unavailable", "confirmation_quote_expired_restart_prepare", nil
		} else if err := e.prices.PriceCache.Set(ctx, key, result.quote); err != nil {
			result.d.Status, result.d.Reason, result.d.Retryable, result.d.USD = "unavailable", "confirmation_cache_write_canceled", true, nil
		}
	}
	e.boldConfirmation = result
	return result
}

func mergeBOLDConfirmationStep(last, extra *dto.StakeDAOPriceResolution, tasks []dto.StakeDAOCalculationTask) *dto.StakeDAOPriceResolution {
	if last == nil {
		return extra
	}
	copy := *last
	copy.Tokens = append([]prices.Resolution(nil), last.Tokens...)
	if extra != nil {
		copy.ElapsedMilliseconds += extra.ElapsedMilliseconds
		for _, v := range extra.Tokens {
			found := false
			for i := range copy.Tokens {
				if copy.Tokens[i].Token == v.Token {
					copy.Tokens[i] = v
					found = true
					break
				}
			}
			if !found {
				copy.Tokens = append(copy.Tokens, v)
			}
		}
	}
	for i := range copy.Tokens {
		for _, task := range tasks {
			if task.Token == copy.Tokens[i].Token {
				copy.Tokens[i] = task.Resolution
				break
			}
		}
	}
	copy.Requested, copy.Available = len(copy.Tokens), 0
	for _, v := range copy.Tokens {
		if v.Status == "available" || v.Status == "cache_hit" {
			copy.Available++
		}
	}
	copy.Status, copy.Reason = "available", ""
	if copy.Available < copy.Requested {
		copy.Status, copy.Reason = "partial", "price_unavailable"
	}
	return &copy
}
