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

	"ABIevm/internal/service/prices"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/shopspring/decimal"
)

type emaRouteFixture struct {
	t           *testing.T
	snapshot    prices.Snapshot
	routes      map[common.Address]stakeDAOEMARoute
	mu          sync.Mutex
	calls       map[string]int
	override    func(common.Address, string, []any) ([]any, error, bool)
	codeFailure error
	badCode     bool
}

var emaFixtureCode = []byte("reviewed pool code")
var emaFixtureImplementation = []byte("reviewed implementation code")

func newEMAFixture(t *testing.T, historical bool) (*stakeDAOPrices, *emaRouteFixture) {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	if historical {
		now = now.Add(-30 * 24 * time.Hour)
	}
	p := newStakeDAOPrices(nil)
	p.api = nil // These tests isolate EMA validation; provider fallback has its own fixtures.
	if historical {
		p = newStakeDAOSnapshotPrices(uint64(now.Unix()))
	}
	f := &emaRouteFixture{t: t, routes: make(map[common.Address]stakeDAOEMARoute), calls: make(map[string]int)}
	for _, route := range stakeDAOEMARoutes {
		route.codeHash = crypto.Keccak256Hash(emaFixtureCode)
		route.implementationHash = crypto.Keccak256Hash(emaFixtureImplementation)
		p.ema.routes[route.token] = route
		f.routes[route.pool] = route
	}
	f.snapshot = prices.Snapshot{Caller: f, Block: 12345, Timestamp: uint64(now.Unix()), Workers: 8}
	return p, f
}
func (f *emaRouteFixture) record(target common.Address, method string, block *big.Int) {
	if block == nil || block.Uint64() != f.snapshot.Block {
		f.t.Errorf("unbound oracle read: %s %s %v", target, method, block)
	}
	f.mu.Lock()
	f.calls[target.Hex()+":"+method]++
	f.mu.Unlock()
}
func (f *emaRouteFixture) CodeAt(ctx context.Context, target common.Address, block *big.Int) ([]byte, error) {
	f.record(target, "code", block)
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	if f.codeFailure != nil {
		return nil, f.codeFailure
	}
	if f.badCode {
		return []byte("unknown"), nil
	}
	if _, ok := f.routes[target]; ok {
		return append([]byte(nil), emaFixtureCode...), nil
	}
	return append([]byte(nil), emaFixtureImplementation...), nil
}
func (f *emaRouteFixture) CallContract(ctx context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	m, e := stakeDAOEMAMethods.MethodById(msg.Data)
	if e != nil {
		return nil, errors.New("unexpected generic price probe")
	}
	args, e := m.Inputs.Unpack(msg.Data[4:])
	if e != nil {
		return nil, e
	}
	target := *msg.To
	f.record(target, m.Name, block)
	if f.override != nil {
		out, err, handled := f.override(target, m.Name, args)
		if handled {
			if err != nil {
				return nil, err
			}
			return m.Outputs.Pack(out...)
		}
	}
	route, pool := f.routes[target]
	var out []any
	switch m.Name {
	case "coins":
		i := int(args[0].(*big.Int).Int64())
		coin := route.anchor
		if i == route.targetIndex {
			coin = route.token
		}
		out = []any{coin}
	case "balances":
		balance := int64(1000000)
		if target == stakeDAOEMARoutes[3].pool {
			balance = 10000000
		}
		out = []any{new(big.Int).Mul(big.NewInt(balance), big.NewInt(1e18))}
	case "decimals":
		d := uint8(18)
		for _, r := range f.routes {
			if target == r.feed {
				d = 8
			}
		}
		out = []any{d}
	case "N_COINS":
		out = []any{big.NewInt(2)}
	case "stored_rates":
		out = []any{[]*big.Int{big.NewInt(1e18), big.NewInt(1e18)}}
	case "ma_exp_time":
		out = []any{big.NewInt(866)}
	case "ma_last_time":
		out = []any{new(big.Int).Add(new(big.Int).Lsh(big.NewInt(int64(f.snapshot.Timestamp)), 128), big.NewInt(int64(f.snapshot.Timestamp)-600))}
	case "price_oracle", "price_oracle0":
		if !pool {
			return nil, errors.New("unknown EMA source")
		}
		raw := big.NewInt(2e18)
		if route.token == stakeDAOEMARoutes[0].token {
			raw = big.NewInt(4e18)
		}
		if route.targetIndex == 1 {
			raw = big.NewInt(800000000000000000)
		}
		if route.token == stakeDAOEMARoutes[3].token {
			raw = big.NewInt(427000000000000000)
		}
		out = []any{raw}
	case "description":
		desc := ""
		for _, r := range f.routes {
			if target == r.feed {
				desc = r.anchorDescription
			}
		}
		out = []any{desc}
	case "latestRoundData":
		answer := big.NewInt(2000 * 1e8)
		if target == stakeDAOEMARoutes[1].feed {
			answer = big.NewInt(99000000)
		}
		if target == stakeDAOEMARoutes[3].feed {
			answer = big.NewInt(14000000)
		}
		updated := big.NewInt(int64(f.snapshot.Timestamp) - 300)
		out = []any{big.NewInt(7), answer, updated, updated, big.NewInt(7)}
	default:
		return nil, errors.New("unexpected price method")
	}
	return m.Outputs.Pack(out...)
}
func (f *emaRouteFixture) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, v := range f.calls {
		n += v
	}
	return n
}

func TestStakeDAOEMARoutesReachPricesAndSwaggerReport(t *testing.T) {
	p, f := newEMAFixture(t, false)
	service := &StakeDAOService{prices: p, chainID: 1, snapshotTime: f.snapshot.Timestamp, client: &emaServiceFixture{fixtureRPC: &fixtureRPC{}, ema: f}}
	tokens := []common.Address{}
	for _, r := range stakeDAOEMARoutes {
		tokens = append(tokens, r.token)
	}
	report, e := service.resolvePoolPrices(context.Background(), f.snapshot.Block, tokens, 8, false)
	if e != nil {
		t.Fatal(e)
	}
	if report.Available != 4 || len(report.EMARoutes) != 4 {
		t.Fatalf("missing EMA report: %+v", report)
	}
	expected := []string{"500", "0.792", "1000", "0.05978"}
	for i, r := range stakeDAOEMARoutes {
		q, e := p.GetTokenQuote(context.Background(), r.token, 1)
		if e != nil || !q.USD.Equal(decimal.RequireFromString(expected[i])) || q.Source != stakeDAOEMASource || q.SourceContract != r.pool || q.BlockNumber != f.snapshot.Block {
			t.Fatalf("bad route %d: %+v %v", i, q, e)
		}
		d := report.EMARoutes[i]
		if d.Status != "available" || !d.CodeVerified || d.ObservationAge == nil || *d.ObservationAge != 600 || d.Anchor == nil || len(d.Sides) != 2 || d.ValidUntil == nil {
			t.Fatalf("incomplete provenance: %+v", d)
		}
		if report.Tokens[i].Route != stakeDAOEMASource {
			t.Fatal("wrong root route", report.Tokens[i])
		}
	}
	raw, e := json.Marshal(report)
	if e != nil || !strings.Contains(string(raw), `"emaRoutes"`) || !strings.Contains(string(raw), `"observationAgeSeconds":600`) {
		t.Fatal("Swagger JSON omitted route evidence", string(raw), e)
	}
	before := f.count()
	report, e = service.resolvePoolPrices(context.Background(), f.snapshot.Block+1, tokens, 8, false)
	if e != nil || f.count() != before {
		t.Fatal("warm report did extra RPC", e)
	}
	for _, d := range report.EMARoutes {
		if !d.CacheHit || d.BlockNumber != f.snapshot.Block || d.RequestedBlockNumber != f.snapshot.Block+1 {
			t.Fatalf("cache provenance lost: %+v", d)
		}
	}
}

// Adapt the existing complete RPC interface without enabling unrelated calls.
type emaServiceFixture struct {
	*fixtureRPC
	ema *emaRouteFixture
}

func (f *emaServiceFixture) CallContract(ctx context.Context, m ethereum.CallMsg, n *big.Int) ([]byte, error) {
	return f.ema.CallContract(ctx, m, n)
}
func (f *emaServiceFixture) CodeAt(ctx context.Context, a common.Address, n *big.Int) ([]byte, error) {
	return f.ema.CodeAt(ctx, a, n)
}

func TestStakeDAOEMARejectsInvalidSourcesAndReportsReasons(t *testing.T) {
	for _, scenario := range []string{"stale", "future", "huge-time", "low-liquidity", "rates", "coins", "count", "window", "zero", "anchor-stale", "anchor-round", "anchor-description", "anchor-decimals", "token-decimals", "code", "http", "revert"} {
		t.Run(scenario, func(t *testing.T) {
			p, f := newEMAFixture(t, false)
			route := p.ema.routes[stakeDAOEMARoutes[1].token]
			reason := ""
			f.override = func(target common.Address, method string, args []any) ([]any, error, bool) {
				switch scenario {
				case "stale":
					reason = "ema_observation_invalid_or_stale"
					if method == "ma_last_time" {
						return []any{big.NewInt(int64(f.snapshot.Timestamp) - 7200)}, nil, true
					}
				case "future":
					reason = "ema_observation_invalid_or_stale"
					if method == "ma_last_time" {
						return []any{big.NewInt(int64(f.snapshot.Timestamp) + 1)}, nil, true
					}
				case "huge-time":
					reason = "ema_observation_invalid_or_stale"
					if method == "ma_last_time" {
						return []any{new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 100), big.NewInt(int64(f.snapshot.Timestamp)))}, nil, true
					}
				case "low-liquidity":
					reason = "ema_liquidity_below_minimum"
					if method == "balances" {
						return []any{big.NewInt(1)}, nil, true
					}
				case "rates":
					reason = "ema_dynamic_rates_unsupported"
					if method == "stored_rates" {
						return []any{[]*big.Int{big.NewInt(1e18), big.NewInt(2e18)}}, nil, true
					}
				case "coins":
					reason = "ema_coin_identity_mismatch"
					if method == "coins" {
						return []any{common.HexToAddress("0x123")}, nil, true
					}
				case "count":
					reason = "ema_coin_count_mismatch"
					if method == "N_COINS" {
						return []any{big.NewInt(3)}, nil, true
					}
				case "window":
					reason = "ema_window_out_of_bounds"
					if method == "ma_exp_time" {
						return []any{big.NewInt(299)}, nil, true
					}
				case "zero":
					reason = "ema_nonpositive_price"
					if method == "price_oracle0" {
						return []any{big.NewInt(0)}, nil, true
					}
				case "anchor-stale":
					reason = "ema_anchor_stale"
					if method == "latestRoundData" {
						u := big.NewInt(int64(f.snapshot.Timestamp) - 25*3600)
						return []any{big.NewInt(7), big.NewInt(1e8), u, u, big.NewInt(7)}, nil, true
					}
				case "anchor-round":
					reason = "ema_anchor_round_invalid"
					if method == "latestRoundData" {
						u := big.NewInt(int64(f.snapshot.Timestamp) - 1)
						return []any{big.NewInt(7), big.NewInt(1e8), u, u, big.NewInt(6)}, nil, true
					}
				case "anchor-description":
					reason = "ema_anchor_identity_mismatch"
					if method == "description" {
						return []any{"ETH / BTC"}, nil, true
					}
				case "anchor-decimals":
					reason = "ema_anchor_decimals_mismatch"
					if method == "decimals" && target == route.feed {
						return []any{uint8(18)}, nil, true
					}
				case "token-decimals":
					reason = "ema_token_decimals_mismatch"
					if method == "decimals" && target == route.token {
						return []any{uint8(6)}, nil, true
					}
				case "revert":
					reason = "ema_contract_call_failed"
					if method == "ma_exp_time" {
						return nil, errors.New("revert; confidential provider body"), true
					}
				}
				return nil, nil, false
			}
			if scenario == "code" {
				f.badCode = true
				reason = "ema_unreviewed_code"
			}
			if scenario == "http" {
				f.codeFailure = rpc.HTTPError{StatusCode: 402, Status: "credential-secret"}
				reason = "rpc_http_error"
			}
			_, d, e := readStakeDAOEMA(context.Background(), f.snapshot, route)
			if e == nil || d.Status == "available" || d.USD != nil || d.Reason != reason {
				t.Fatalf("bad rejection %s: %+v %v expected %s", scenario, d, e, reason)
			}
			if scenario == "http" && !errors.Is(e, prices.ErrPriceRPCUnavailable) {
				t.Fatal("HTTP failure not fatal")
			}
			raw, _ := json.Marshal(d)
			if strings.Contains(string(raw), "confidential") || strings.Contains(string(raw), "credential-secret") {
				t.Fatal("provider data leaked")
			}
		})
	}
}

func TestStakeDAOEMAUsesSnapshotTimeAndDoesNotUseLegacyPeg(t *testing.T) {
	p, f := newEMAFixture(t, true)
	token := stakeDAOEMARoutes[1].token
	_ = p.PriceCache.Set(context.Background(), prices.TokenKey{ChainID: 1, Address: token}, prices.Quote{USD: decimal.NewFromInt(1), Source: "protocol_peg", UpdatedAt: time.Unix(int64(f.snapshot.Timestamp), 0)})
	if _, e := p.GetTokenPrice(context.Background(), token, 1); e == nil {
		t.Fatal("accepted legacy peg")
	}
	if e := p.EnsurePricesAt(context.Background(), 1, []common.Address{token}, f.snapshot); e != nil {
		t.Fatal(e)
	}
	q, e := p.GetTokenQuote(context.Background(), token, 1)
	if e != nil || q.USD.String() != "0.792" || q.UpdatedAt.Unix() != int64(f.snapshot.Timestamp) {
		t.Fatal("historical snapshot not used", q, e)
	}
	p.now = func() time.Time { return time.Unix(int64(f.snapshot.Timestamp), 0).Add(16 * time.Minute) }
	if _, e := p.GetTokenQuote(context.Background(), token, 1); !errors.Is(e, prices.ErrPriceUnavailable) {
		t.Fatal("expired route cache survived")
	}
}

func TestStakeDAOEMADeadlineInheritsAnchorAndObservation(t *testing.T) {
	for _, limit := range []string{"anchor", "ema"} {
		t.Run(limit, func(t *testing.T) {
			p, f := newEMAFixture(t, false)
			route := p.ema.routes[stakeDAOEMARoutes[1].token]
			f.override = func(_ common.Address, m string, _ []any) ([]any, error, bool) {
				if limit == "ema" && m == "ma_last_time" {
					return []any{big.NewInt(int64(f.snapshot.Timestamp) - 7200 + 60)}, nil, true
				}
				if limit == "anchor" && m == "latestRoundData" {
					u := big.NewInt(int64(f.snapshot.Timestamp) - 25*3600 + 60)
					return []any{big.NewInt(7), big.NewInt(1e8), u, u, big.NewInt(7)}, nil, true
				}
				return nil, nil, false
			}
			q, _, e := readStakeDAOEMA(context.Background(), f.snapshot, route)
			if e != nil || q.ValidUntil.Unix() != int64(f.snapshot.Timestamp)+60 {
				t.Fatal("hard deadline extended", q, e)
			}
		})
	}
}

func TestStakeDAOEMADeduplicatesConcurrentDependencyReads(t *testing.T) {
	p, f := newEMAFixture(t, false)
	token := stakeDAOEMARoutes[1].token
	cycle := &stakeDAOAPICycle{ctx: context.Background(), chainID: 1, snapshot: f.snapshot}
	ctx := context.WithValue(context.WithValue(context.Background(), stakeDAOAPICycleKey{}, cycle), stakeDAOAPIFetchKey{}, true)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, e := p.Get(ctx, prices.TokenKey{ChainID: 1, Address: token})
			if e != nil || !ok {
				t.Error("dependency missing", e)
			}
		}()
	}
	wg.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	for key, n := range f.calls {
		expected := 1
		if strings.HasSuffix(key, ":coins") || strings.HasSuffix(key, ":balances") {
			expected = 2
		}
		if n != expected {
			t.Fatal("duplicate source read", key, n)
		}
	}
}

type emaLPFixture struct {
	ema *emaRouteFixture
	nav prices.ContractCaller
	lp  common.Address
}

func (f *emaLPFixture) CodeAt(ctx context.Context, a common.Address, n *big.Int) ([]byte, error) {
	return f.ema.CodeAt(ctx, a, n)
}
func (f *emaLPFixture) CallContract(ctx context.Context, msg ethereum.CallMsg, n *big.Int) ([]byte, error) {
	if *msg.To == f.lp {
		if m, e := stakeDAOEMAMethods.MethodById(msg.Data); e == nil && m.Name == "coins" {
			args, _ := m.Inputs.Unpack(msg.Data[4:])
			if args[0].(*big.Int).Sign() == 0 {
				return m.Outputs.Pack(stakeDAOEMARoutes[1].token)
			}
		}
		return f.nav.CallContract(ctx, msg, n)
	}
	for _, r := range f.ema.routes {
		if *msg.To == r.token || *msg.To == r.pool || *msg.To == r.feed {
			return f.ema.CallContract(ctx, msg, n)
		}
	}
	return f.nav.CallContract(ctx, msg, n)
}
func TestStakeDAOEMAPricesLPDependencyAndBoundsLPExpiry(t *testing.T) {
	p, lp, snap := newStakeDAOAPILPFixture(t, time.Minute)
	testProvider, f := newEMAFixture(t, false)
	p.ema = testProvider.ema
	f.snapshot.Block = snap.Block
	f.snapshot.Timestamp = snap.Timestamp
	f.override = func(_ common.Address, m string, _ []any) ([]any, error, bool) {
		if m == "ma_last_time" {
			return []any{big.NewInt(int64(snap.Timestamp) - 7200 + 60)}, nil, true
		}
		return nil, nil, false
	}
	snap.Caller = &emaLPFixture{ema: f, nav: snap.Caller, lp: lp}
	if e := p.EnsurePricesAt(context.Background(), 1, []common.Address{lp}, snap); e != nil {
		t.Fatal("EMA could not enter shared LP NAV", e)
	}
	q, e := p.GetTokenQuote(context.Background(), lp, 1)
	if e != nil || !q.USD.Equal(decimal.RequireFromString("0.896")) || q.ValidUntil.Unix() != int64(snap.Timestamp)+60 {
		t.Fatal("LP formula or dependency expiry wrong", q, e)
	}
	p.now = func() time.Time { return time.Unix(int64(snap.Timestamp)+61, 0) }
	if _, e = p.GetTokenQuote(context.Background(), lp, 1); !errors.Is(e, prices.ErrPriceUnavailable) {
		t.Fatal("LP survived expired EMA", e)
	}
}
func TestStakeDAOEMAValidationFailureIsVisibleInReportAndDoesNotFallback(t *testing.T) {
	p, f := newEMAFixture(t, false)
	f.badCode = true
	service := &StakeDAOService{prices: p, chainID: 1, snapshotTime: f.snapshot.Timestamp, client: &emaServiceFixture{fixtureRPC: &fixtureRPC{}, ema: f}}
	report, e := service.resolvePoolPrices(context.Background(), f.snapshot.Block, []common.Address{stakeDAOEMARoutes[1].token}, 1, false)
	if e != nil || report.Available != 0 || len(report.EMARoutes) != 1 || report.EMARoutes[0].Reason != "ema_unreviewed_code" || report.Tokens[0].Reason != "ema_unreviewed_code" {
		t.Fatal("rejection was hidden", report, e)
	}
	if f.count() != 1 {
		t.Fatal("invalid EMA fell back to protocol/peg/generic probes", f.count())
	}
	f.badCode = false
	f.codeFailure = rpc.HTTPError{StatusCode: 402, Status: "secret"}
	if _, e = service.resolvePoolPrices(context.Background(), f.snapshot.Block, []common.Address{stakeDAOEMARoutes[1].token}, 1, false); !errors.Is(e, ErrRPCUnavailable) {
		t.Fatal("fatal RPC error was hidden", e)
	}
}

type cvxCRVLPFixture struct {
	ema     *emaRouteFixture
	methods abi.ABI
}

func (f *cvxCRVLPFixture) CodeAt(ctx context.Context, address common.Address, block *big.Int) ([]byte, error) {
	return f.ema.CodeAt(ctx, address, block)
}

func (f *cvxCRVLPFixture) CallContract(ctx context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error) {
	route := stakeDAOEMARoutes[3]
	method, err := f.methods.MethodById(msg.Data)
	if err != nil {
		return f.ema.CallContract(ctx, msg, block)
	}
	args, err := method.Inputs.Unpack(msg.Data[4:])
	if err != nil {
		return nil, err
	}
	if *msg.To == route.pool && method.Name == "totalSupply" {
		f.ema.record(*msg.To, method.Name, block)
		return method.Outputs.Pack(new(big.Int).Mul(big.NewInt(20000000), big.NewInt(1e18)))
	}
	registry := common.HexToAddress("0xf98b45fa17de75fb1ad0e7afd971b0ca00e379fc")
	if *msg.To == registry {
		f.ema.record(*msg.To, method.Name, block)
		switch method.Name {
		case "get_pool_from_lp_token", "get_lp_token":
			return method.Outputs.Pack(route.pool)
		case "is_meta":
			return method.Outputs.Pack(false)
		case "get_n_coins":
			return method.Outputs.Pack(big.NewInt(2))
		case "get_coins":
			return method.Outputs.Pack([8]common.Address{route.anchor, route.token})
		case "get_balances", "get_decimals":
			var values [8]*big.Int
			for i := range values {
				values[i] = big.NewInt(0)
			}
			if method.Name == "get_balances" {
				values[0] = new(big.Int).Mul(big.NewInt(10000000), big.NewInt(1e18))
				values[1] = new(big.Int).Set(values[0])
			} else {
				values[0] = big.NewInt(18)
				values[1] = big.NewInt(18)
			}
			return method.Outputs.Pack(values)
		}
	}
	if method.Name == "getFeed" {
		f.ema.record(*msg.To, method.Name, block)
		if args[0].(common.Address) == route.anchor {
			return method.Outputs.Pack(route.feed)
		}
		return nil, priceRevertError{}
	}
	if method.Name == "get_implementation_address" {
		f.ema.record(*msg.To, method.Name, block)
		return method.Outputs.Pack(common.Address{})
	}
	return f.ema.CallContract(ctx, msg, block)
}

// Exercise the real MetaRegistry NAV path, not a separately implemented LP formula.
func TestStakeDAOCvxCRVDiscountFlowsThroughLPAndExpires(t *testing.T) {
	for _, historical := range []bool{false, true} {
		name := "current"
		if historical {
			name = "strict_historical"
		}
		t.Run(name, func(t *testing.T) {
			p, f := newEMAFixture(t, historical)
			methods, err := abi.JSON(strings.NewReader(`[
{"type":"function","name":"getFeed","inputs":[{"type":"address"},{"type":"address"}],"outputs":[{"type":"address"}]},
{"type":"function","name":"get_implementation_address","inputs":[{"type":"address"}],"outputs":[{"type":"address"}]},
{"type":"function","name":"get_pool_from_lp_token","inputs":[{"type":"address"}],"outputs":[{"type":"address"}]},
{"type":"function","name":"get_lp_token","inputs":[{"type":"address"}],"outputs":[{"type":"address"}]},
{"type":"function","name":"is_meta","inputs":[{"type":"address"}],"outputs":[{"type":"bool"}]},
{"type":"function","name":"get_n_coins","inputs":[{"type":"address"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"get_coins","inputs":[{"type":"address"}],"outputs":[{"type":"address[8]"}]},
{"type":"function","name":"get_balances","inputs":[{"type":"address"}],"outputs":[{"type":"uint256[8]"}]},
{"type":"function","name":"get_decimals","inputs":[{"type":"address"}],"outputs":[{"type":"uint256[8]"}]},
{"type":"function","name":"totalSupply","inputs":[],"outputs":[{"type":"uint256"}]}
]`))
			if err != nil {
				t.Fatal(err)
			}
			f.override = func(_ common.Address, method string, _ []any) ([]any, error, bool) {
				if method == "ma_last_time" {
					return []any{big.NewInt(int64(f.snapshot.Timestamp) - 7200 + 60)}, nil, true
				}
				return nil, nil, false
			}
			snapshot := f.snapshot
			snapshot.Caller = &cvxCRVLPFixture{ema: f, methods: methods}
			route := stakeDAOEMARoutes[3]
			if err = p.EnsurePricesAt(context.Background(), 1, []common.Address{route.pool}, snapshot); err != nil {
				t.Fatal(err)
			}
			cvx, err := p.GetTokenQuote(context.Background(), route.token, 1)
			if err != nil || !cvx.USD.Equal(decimal.RequireFromString("0.05978")) || cvx.USD.Equal(decimal.RequireFromString("0.14")) {
				t.Fatal("cvxCRV discount lost", cvx, err)
			}
			lp, err := p.GetTokenQuote(context.Background(), route.pool, 1)
			if err != nil || !lp.USD.Equal(decimal.RequireFromString("0.09989")) || lp.Source != "curve_metaregistry_nav" || lp.BlockNumber != snapshot.Block || lp.ValidUntil.Unix() != int64(snapshot.Timestamp)+60 {
				t.Fatal("bad LP NAV or expiry", lp, err)
			}
			p.now = func() time.Time { return time.Unix(int64(snapshot.Timestamp)+61, 0) }
			if _, err = p.GetTokenQuote(context.Background(), route.pool, 1); !errors.Is(err, prices.ErrPriceUnavailable) {
				t.Fatal("LP survived expired cvxCRV source", err)
			}
		})
	}
}

func TestStakeDAOCvxCRVStaleRouteStaysUnavailable(t *testing.T) {
	p, f := newEMAFixture(t, false)
	f.override = func(_ common.Address, method string, _ []any) ([]any, error, bool) {
		if method == "ma_last_time" {
			return []any{big.NewInt(int64(f.snapshot.Timestamp) - 7200)}, nil, true
		}
		return nil, nil, false
	}
	service := &StakeDAOService{prices: p, chainID: 1, snapshotTime: f.snapshot.Timestamp, client: &emaServiceFixture{fixtureRPC: &fixtureRPC{}, ema: f}}
	report, err := service.resolvePoolPrices(context.Background(), f.snapshot.Block, []common.Address{stakeDAOEMARoutes[3].token}, 1, false)
	if err != nil || report.Available != 0 || len(report.EMARoutes) != 1 || report.EMARoutes[0].Reason != "ema_observation_invalid_or_stale" || report.Tokens[0].Reason != "ema_observation_invalid_or_stale" {
		t.Fatal("stale cvxCRV reason lost", report, err)
	}
	if _, err = p.GetTokenPrice(context.Background(), stakeDAOEMARoutes[3].token, 1); !errors.Is(err, prices.ErrPriceUnavailable) {
		t.Fatal("stale EMA became a peg quote", err)
	}
}

// This protects the actual strict diagnostics entry point. Copying only the
// registry cannot help a build that still selects prices.NewSnapshotPriceService.
func TestStakeDAOCvxCRVStrictDiagnosticsSelectsLocalEMAProvider(t *testing.T) {
	service, fixture := newPoolFixture(t)
	gauge := common.HexToAddress("0xfb18127c1471131468a1aad4785c19678e521d86")
	fixture.vaults[gauge] = common.HexToAddress("0xbb")
	fixture.assets[gauge] = stakeDAOEMARoutes[3].token
	fixture.headerTime = uint64(time.Now().Truncate(time.Second).Unix())
	decimals := uint8(18)
	fixture.assetDecimals = &decimals
	response, err := service.GetGaugeDiagnosticsAt(context.Background(), "ethereum", []common.Address{gauge}, DiagnosticOptions{StrictPrices: true})
	if err != nil {
		t.Fatal(err)
	}
	if !response.StrictPrices || response.PriceResolution == nil || response.PoolReads == nil || len(response.Pools) != 1 || len(response.PriceResolution.EMARoutes) != 1 {
		t.Fatalf("strict diagnostics bypassed local EMA/report integration: %+v", response)
	}
	route := response.PriceResolution.EMARoutes[0]
	// The fixture intentionally supplies unreviewed code. Reject it, but expose
	// why; a legacy generic provider would never reach this guard or this report.
	if route.Token != stakeDAOEMARoutes[3].token || route.Reason != "ema_unreviewed_code" || route.FailedMethod != "eth_getCode" || route.BlockNumber != fixture.latest || fixture.codeReads == 0 {
		t.Fatalf("EMA registry was not invoked by strict diagnostics: %+v codeReads=%d", route, fixture.codeReads)
	}
	raw, err := json.Marshal(response)
	if err != nil || !strings.Contains(string(raw), `"priceResolution"`) || !strings.Contains(string(raw), `"poolReads"`) || !strings.Contains(string(raw), `"emaRoutes"`) {
		t.Fatal("strict diagnostic JSON lost required evidence", string(raw), err)
	}
}
