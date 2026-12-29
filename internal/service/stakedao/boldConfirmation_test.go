package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/shopspring/decimal"
)

var boldConfirmationFixtureMethods = func() abi.ABI {
	var methods []any
	_ = json.Unmarshal([]byte(boldConfirmationABI), &methods)
	var extra []any
	_ = json.Unmarshal([]byte(`[{"type":"function","name":"is_meta","inputs":[{"type":"address"}],"outputs":[{"type":"bool"}]},{"type":"function","name":"totalSupply","inputs":[],"outputs":[{"type":"uint256"}]}]`), &extra)
	data, _ := json.Marshal(append(methods, extra...))
	a, err := abi.JSON(strings.NewReader(string(data)))
	if err != nil {
		panic(err)
	}
	return a
}()

type boldConfirmationFixture struct {
	stakeDAORPC
	mu            sync.Mutex
	end           uint64
	stamp         uint64
	headers       map[uint64]int
	priceBlocks   []uint64
	logQueries    []ethereum.FilterQuery
	curveAge      uint64
	ema           *big.Int
	window        int64
	ratesBad      bool
	identityBad   bool
	feedUpdated   uint64
	feedAnswer    int64
	zeroLiquidity uint64
	missingSlot   uint64
	reorg         uint64
	quoterBad     bool
	activityMode  string
	logMode       string
	allSlotsFail  bool
}

func newBOLDConfirmationFixture() *boldConfirmationFixture {
	now := uint64(time.Now().Truncate(time.Second).Unix())
	return &boldConfirmationFixture{end: 4500, stamp: now, headers: make(map[uint64]int), curveAge: 8000, ema: big.NewInt(1000000000000000000), window: 866, feedUpdated: now - 10, feedAnswer: 100000000}
}
func (c *boldConfirmationFixture) h(n uint64) *types.Header {
	return &types.Header{Number: new(big.Int).SetUint64(n), Time: c.stamp - (c.end-n)*12}
}
func (c *boldConfirmationFixture) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	v := n.Uint64()
	c.headers[v]++
	h := c.h(v)
	if v == c.reorg && c.headers[v] > 1 {
		h.Extra = []byte("fork")
	}
	return h, nil
}
func boldFixtureSqrt() *big.Int {
	return new(big.Int).Div(new(big.Int).Lsh(big.NewInt(1), 96), big.NewInt(1000000))
}
func (c *boldConfirmationFixture) CallContract(ctx context.Context, msg ethereum.CallMsg, n *big.Int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(msg.Data) < 4 || msg.To == nil {
		return nil, errors.New("bad fixture request")
	}
	m, err := boldConfirmationFixtureMethods.MethodById(msg.Data[:4])
	if err != nil {
		if c.stakeDAORPC != nil {
			return c.stakeDAORPC.CallContract(ctx, msg, n)
		}
		return nil, err
	}
	a, err := m.Inputs.Unpack(msg.Data[4:])
	if err != nil {
		return nil, err
	}
	b := n.Uint64()
	target := *msg.To
	c.mu.Lock()
	c.priceBlocks = append(c.priceBlocks, b)
	c.mu.Unlock()
	pack := func(v ...any) ([]byte, error) { return m.Outputs.Pack(v...) }
	switch m.Name {
	case "coins":
		if a[0].(*big.Int).Sign() == 0 {
			return pack(boldRouteToken)
		}
		return pack(boldUSDC)
	case "N_COINS":
		return pack(big.NewInt(2))
	case "is_meta":
		return pack(false)
	case "totalSupply":
		return pack(new(big.Int).Mul(big.NewInt(4000000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)))
	case "stored_rates":
		x := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
		y := new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)
		if c.ratesBad {
			x.Add(x, big.NewInt(1))
		}
		return pack([]*big.Int{x, y})
	case "balances":
		if a[0].(*big.Int).Sign() == 0 {
			return pack(new(big.Int).Mul(big.NewInt(2000000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)))
		}
		return pack(big.NewInt(2000000000000))
	case "decimals":
		if target == boldUSDC {
			return pack(uint8(6))
		}
		if target == common.HexToAddress("0x123") {
			return pack(uint8(8))
		}
		return pack(uint8(18))
	case "ma_last_time":
		time := new(big.Int).SetUint64(c.stamp - c.curveAge)
		return pack(new(big.Int).Or(new(big.Int).Lsh(new(big.Int).Set(time), 128), time))
	case "ma_exp_time":
		return pack(big.NewInt(c.window))
	case "price_oracle":
		return pack(c.ema)
	case "getFeed":
		return pack(common.HexToAddress("0x123"))
	case "latestRoundData":
		return pack(big.NewInt(2), big.NewInt(c.feedAnswer), new(big.Int).SetUint64(c.feedUpdated-1), new(big.Int).SetUint64(c.feedUpdated), big.NewInt(2))
	case "getPool":
		if c.identityBad {
			return pack(common.HexToAddress("0xbad"))
		}
		return pack(boldV3Pool)
	case "factory":
		return pack(boldV3Factory)
	case "token0":
		return pack(boldRouteToken)
	case "token1":
		return pack(boldUSDC)
	case "fee":
		return pack(big.NewInt(500))
	case "slot0":
		if b == c.missingSlot || c.allSlotsFail {
			return nil, rpc.HTTPError{StatusCode: 403, Body: []byte("https://rpc.invalid/SECRET")}
		}
		return pack(boldFixtureSqrt(), big.NewInt(-276325), uint16(0), uint16(1), uint16(1), uint8(0), true)
	case "liquidity":
		if b == c.zeroLiquidity {
			return pack(big.NewInt(0))
		}
		return pack(new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil))
	case "quoteExactInputSingle":
		params := *abi.ConvertType(a[0], new(boldQuoteParams)).(*boldQuoteParams)
		out := new(big.Int).Set(params.AmountIn)
		if params.TokenIn == boldUSDC {
			out.Mul(out, big.NewInt(1000000000000))
		} else {
			out.Div(out, big.NewInt(1000000000000))
		}
		fee := int64(9995)
		if c.quoterBad {
			fee = 9800
		}
		out.Mul(out, big.NewInt(fee)).Div(out, big.NewInt(10000))
		return pack(out, boldFixtureSqrt(), uint32(1), big.NewInt(100000))
	}
	if c.stakeDAORPC != nil {
		return c.stakeDAORPC.CallContract(ctx, msg, n)
	}
	return nil, errors.New("unknown fixture call")
}
func (c *boldConfirmationFixture) FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.logQueries = append(c.logQueries, q)
	c.mu.Unlock()
	if c.logMode == "range10" && q.ToBlock.Uint64()-q.FromBlock.Uint64() >= 10 {
		return nil, rpc.HTTPError{StatusCode: 400}
	}
	offsets := []uint64{100, 60, 10}
	if c.activityMode == "old" {
		offsets = []uint64{500, 400, 300}
	}
	if c.activityMode == "clustered" {
		offsets = []uint64{12, 11, 10}
	}
	var result []types.Log
	for i, off := range offsets {
		block := c.end - off
		if block < q.FromBlock.Uint64() || block > q.ToBlock.Uint64() {
			continue
		}
		volume := int64(400000000)
		if c.activityMode == "small" {
			volume = 1000000
		}
		a1 := big.NewInt(volume)
		a0 := new(big.Int).Neg(new(big.Int).Mul(new(big.Int).Set(a1), big.NewInt(1000000000000)))
		data, err := boldConfirmationMethods.Events["Swap"].Inputs.NonIndexed().Pack(a0, a1, boldFixtureSqrt(), big.NewInt(1000000000000000), big.NewInt(-276325))
		if err != nil {
			return nil, err
		}
		log := types.Log{Address: boldV3Pool, BlockNumber: block, BlockHash: c.h(block).Hash(), TxHash: common.BigToHash(new(big.Int).SetUint64(block)), Index: uint(i), Data: data, Topics: []common.Hash{boldConfirmationMethods.Events["Swap"].ID, common.BigToHash(big.NewInt(1)), common.BigToHash(big.NewInt(2))}}
		if c.logMode == "wronghash" {
			log.BlockHash = common.HexToHash("0xbad")
		}
		result = append(result, log)
		if c.logMode == "duplicate" {
			result = append(result, log)
		}
		if c.logMode == "conflict" {
			copy := log
			copy.Data = append([]byte(nil), log.Data...)
			copy.Data[0] ^= 1
			result = append(result, copy)
		}
	}
	return result, nil
}

func TestBOLDConfirmationAcceptsOnlyFullyValidatedEvidence(t *testing.T) {
	c := newBOLDConfirmationFixture()
	s := &StakeDAOService{client: c, chainID: 1}
	r := s.readBOLDConfirmation(context.Background(), c.h(c.end))
	if r.d.Status != "confirmed" || r.d.Reason != "" || r.quote.Source != boldConfirmedSource || !r.quote.USD.Equal(decimal.NewFromInt(1)) || len(r.d.Samples) != 31 || len(r.d.Depth) != 2 || r.d.VolumeUSDC != "1200" || r.d.WindowSwapBlocks != 3 || r.d.WindowSeconds != 1440 || r.d.CurveObservationAgeSeconds == nil || *r.d.CurveObservationAgeSeconds != 8000 {
		t.Fatalf("valid evidence not accepted: %+v", r.d)
	}
	if !r.quote.ValidUntil.Equal(time.Unix(int64(c.stamp+300), 0)) || r.quote.BlockNumber != c.end || r.d.RPCAttempts > boldConfirmationRPCBudget {
		t.Fatal("wrong confirmation lifetime/budget")
	}
	for i, frame := range r.d.Samples {
		if frame.BlockNumber != c.end-120+uint64(i)*4 || frame.BlockHash != c.h(frame.BlockNumber).Hash() {
			t.Fatal("sample window changed")
		}
	}
}

func TestBOLDConfirmationRejectsMissingUnsafeAndUnconfirmedInputs(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*boldConfirmationFixture)
	}{
		{"fresh", "curve_confirmation_not_required", func(c *boldConfirmationFixture) { c.curveAge = 7199 }},
		{"zero_time", "curve_timestamp_invalid", func(c *boldConfirmationFixture) { c.curveAge = c.stamp }},
		{"dynamic_rates", "curve_dynamic_rates_unsupported", func(c *boldConfirmationFixture) { c.ratesBad = true }},
		{"wrong_pool", "uniswap_factory_pool_mismatch", func(c *boldConfirmationFixture) { c.identityBad = true }},
		{"bad_window", "curve_window_invalid", func(c *boldConfirmationFixture) { c.window = 299 }},
		{"stale_anchor", "usd_feed_round_invalid_or_stale", func(c *boldConfirmationFixture) { c.feedUpdated = c.stamp - 90000 }},
		{"zero_anchor", "usd_feed_round_invalid_or_stale", func(c *boldConfirmationFixture) { c.feedAnswer = 0 }},
		{"missing_sample", "rpc_http_error", func(c *boldConfirmationFixture) { c.missingSlot = c.end - 16 }},
		{"empty_historical_liquidity", "uniswap_active_liquidity_zero", func(c *boldConfirmationFixture) { c.zeroLiquidity = c.end - 20 }},
		{"prices_diverge", "curve_uniswap_prices_diverge", func(c *boldConfirmationFixture) { c.ema = big.NewInt(980000000000000000) }},
		{"low_volume", "uniswap_volume_below_minimum", func(c *boldConfirmationFixture) { c.activityMode = "small" }},
		{"no_window_swaps", "uniswap_recent_swap_required", func(c *boldConfirmationFixture) { c.activityMode = "old" }},
		{"clustered_activity", "uniswap_window_activity_not_distributed", func(c *boldConfirmationFixture) { c.activityMode = "clustered" }},
		{"poor_real_depth", "uniswap_depth_insufficient", func(c *boldConfirmationFixture) { c.quoterBad = true }},
		{"wrong_log_hash", "swap_block_hash_mismatch", func(c *boldConfirmationFixture) { c.logMode = "wronghash" }},
		{"conflicting_duplicate", "conflicting_duplicate_swap_log", func(c *boldConfirmationFixture) { c.logMode = "conflict" }},
		{"reorg", "historical_snapshot_changed", func(c *boldConfirmationFixture) { c.reorg = c.end - 4 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newBOLDConfirmationFixture()
			tc.change(c)
			r := (&StakeDAOService{client: c, chainID: 1}).readBOLDConfirmation(context.Background(), c.h(c.end))
			if r.d.Status == "confirmed" || r.d.Reason != tc.reason || r.quote.USD.IsPositive() {
				t.Fatalf("unsafe evidence admitted/wrong reason: %+v", r.d)
			}
			data, _ := json.Marshal(r.d)
			if strings.Contains(string(data), "SECRET") || strings.Contains(string(data), "rpc.invalid") {
				t.Fatal("RPC credential text leaked")
			}
		})
	}
}

func TestBOLDConfirmationDeduplicatesLogsAndAdaptsToRangeLimits(t *testing.T) {
	for _, mode := range []string{"duplicate", "range10"} {
		c := newBOLDConfirmationFixture()
		c.logMode = mode
		r := (&StakeDAOService{client: c, chainID: 1}).readBOLDConfirmation(context.Background(), c.h(c.end))
		if r.d.Status != "confirmed" || r.d.VolumeUSDC != "1200" || r.d.Swaps != 3 {
			t.Fatalf("duplicate/range handling failed: %+v", r.d)
		}
	}
}

func TestBOLDConfirmationUsesActualUSDAnchor(t *testing.T) {
	c := newBOLDConfirmationFixture()
	c.feedAnswer = 98000000
	r := (&StakeDAOService{client: c, chainID: 1}).readBOLDConfirmation(context.Background(), c.h(c.end))
	if r.d.Status != "confirmed" || !r.quote.USD.Equal(decimal.RequireFromString("0.98")) {
		t.Fatal("USDC/BOLD was implicitly pegged to one dollar", r.d)
	}
}

func TestCalculationFreshBOLDEMAKeepsOriginalRoute(t *testing.T) {
	s, f := newPoolFixture(t)
	c := newBOLDConfirmationFixture()
	c.stakeDAORPC = f
	c.end = f.latest
	c.curveAge = 3600
	f.headerTime = c.stamp
	f.fullPrimary = true
	f.vaults[boldRouteGauge], f.assets[boldRouteGauge] = boldYieldVault, boldYieldAsset
	s.dial = func(context.Context, string) (stakeDAORPC, error) { return c, nil }
	prepared, err := s.PrepareCalculation(context.Background(), "ethereum", CalculationOptions{Gauges: []common.Address{boldRouteGauge}, StrictPrices: true})
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 8)
	if err != nil {
		t.Fatal(err)
	}
	if r.Pools[0].TVL == nil || r.Pools[0].Diagnostics.BOLDConfirmation != nil || len(c.logQueries) != 0 {
		t.Fatal("fresh Curve route unexpectedly used confirmation", r)
	}
	e, _ := s.calculations.get("ethereum", prepared.CalculationID)
	q, err := e.prices.GetTokenQuote(context.Background(), boldRouteToken, 1)
	if err != nil || q.Source != "curve_ema_usd" {
		t.Fatal("original source replaced", q, err)
	}
}

func TestBOLDConfirmationCancellationAndBudget(t *testing.T) {
	c := newBOLDConfirmationFixture()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := (&StakeDAOService{client: c, chainID: 1}).readBOLDConfirmation(ctx, c.h(c.end))
	if r.d.Status == "confirmed" || !r.d.Retryable || r.d.Reason != "confirmation_deadline" {
		t.Fatal("cancellation ignored", r.d)
	}
	reader := &boldConfirmationReader{ctx: context.Background()}
	reader.used.Store(boldConfirmationRPCBudget)
	if err := reader.reserve(); err == nil {
		t.Fatal("RPC bound ignored")
	}
}

func TestCalculationBOLDConfirmedPriceFeedsExistingLPNAVAndAgesAsSnapshot(t *testing.T) {
	s, f := newPoolFixture(t)
	c := newBOLDConfirmationFixture()
	c.stakeDAORPC = f
	c.end = f.latest
	f.headerTime = c.stamp
	f.fullPrimary = true
	f.vaults[boldRouteGauge], f.assets[boldRouteGauge] = boldYieldVault, boldYieldAsset
	s.dial = func(context.Context, string) (stakeDAORPC, error) { return c, nil }
	prepared, err := s.PrepareCalculation(context.Background(), "ethereum", CalculationOptions{Gauges: []common.Address{boldRouteGauge}, StrictPrices: true})
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 8)
	if err != nil {
		t.Fatal(err)
	}
	p := result.Pools[0]
	if p.Diagnostics.BOLDConfirmation == nil || p.Diagnostics.BOLDConfirmation.Status != "confirmed" || p.TVL == nil || p.APR == nil {
		t.Fatalf("confirmation not connected to real LP/reward valuation: %+v", result)
	}
	e, _ := s.calculations.get("ethereum", prepared.CalculationID)
	q, err := e.prices.GetTokenQuote(context.Background(), boldRouteToken, 1)
	if err != nil || q.Source != boldConfirmedSource {
		t.Fatal("source marker lost", q, err)
	}
	lp, err := e.prices.GetTokenQuote(context.Background(), boldYieldAsset, 1)
	if err != nil || !lp.USD.Equal(decimal.NewFromInt(1)) || !lp.ValidUntil.Equal(q.ValidUntil) {
		t.Fatal("existing NAV did not inherit confirmation deadline", lp, err)
	}
	c.mu.Lock()
	reads := len(c.priceBlocks)
	c.mu.Unlock()
	again, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 8)
	if err != nil || !again.Pools[0].Diagnostics.BOLDConfirmation.CacheHit {
		t.Fatal("completed confirmation not reused", err)
	}
	c.mu.Lock()
	if len(c.priceBlocks) != reads {
		t.Fatal("cached continuation repeated historical contract calls")
	}
	c.mu.Unlock()
	e.prices.now = func() time.Time { return q.ValidUntil }
	s.calculations.now = func() time.Time { return q.ValidUntil }
	expired, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 8)
	if err != nil || expired.Pools[0].TVL == nil || expired.Pools[0].APR == nil || expired.Pools[0].CurrentFreshness.CurrentAPRAvailable {
		t.Fatal("snapshot quote lost or expired confirmation presented as current", err)
	}
}
