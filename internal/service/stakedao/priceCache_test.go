package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ABIevm/internal/service/prices"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

type stakeDAOTestTransport func(*http.Request) (*http.Response, error)

func (f stakeDAOTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type stakeDAOPriceCaller func(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error)

func (f stakeDAOPriceCaller) CallContract(ctx context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error) {
	return f(ctx, msg, block)
}

func TestStakeDAOPriceCacheUsesLlamaOnceAndPreservesOriginalTime(t *testing.T) {
	base := prices.NewTokenPriceService(prices.NewMemoryStore(), nil)
	p := newStakeDAOPrices(base)
	now := time.Now().Truncate(time.Second)
	p.now = func() time.Time { return now }
	timestamp := now.Add(-4 * time.Minute).Unix()
	token := stakeDAOAPIBaseTokens[0]
	var calls atomic.Int32
	p.api = prices.NewLlamaSource(&http.Client{Transport: stakeDAOTestTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if !strings.HasPrefix(req.URL.String(), "https://coins.llama.fi/prices/current/") {
			t.Error("unexpected source URL")
		}
		body, _ := json.Marshal(map[string]any{"coins": map[string]any{"ethereum:" + strings.ToLower(token.Hex()): map[string]any{"price": 0.998, "timestamp": timestamp}, "ethereum:0x0000000000000000000000000000000000000000": map[string]any{"price": 999, "timestamp": timestamp}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
	})})
	caller := stakeDAOPriceCaller(func(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
		return nil, errors.New("unexpected RPC")
	})
	snap := prices.Snapshot{Caller: caller, Block: 123, Timestamp: uint64(now.Unix())}
	if _, err := p.GetTokenPrice(context.Background(), token, 1); !errors.Is(err, prices.ErrPriceUnavailable) || calls.Load() != 0 {
		t.Fatal("cache read initiated HTTP")
	}
	for range 2 {
		if err := p.EnsurePricesAt(context.Background(), 1, []common.Address{token}, snap); err != nil {
			t.Fatal(err)
		}
	}
	q, err := p.GetTokenQuote(context.Background(), token, 1)
	if err != nil || calls.Load() != 1 || !q.USD.Equal(decimal.RequireFromString("0.998")) || q.Source != "defillama_current" || q.UpdatedAt.Unix() != timestamp || q.ValidUntil.Unix() != timestamp+3600 || q.BlockNumber != 0 {
		t.Fatalf("price/provenance/freshness lost: %+v %v calls=%d", q, err, calls.Load())
	}
	if _, err := p.GetTokenPrice(context.Background(), common.Address{}, 1); err == nil {
		t.Fatal("accepted unrequested zero address")
	}
	p.now = func() time.Time { return now.Add(57 * time.Minute) }
	if _, err := p.GetTokenPrice(context.Background(), token, 1); !errors.Is(err, prices.ErrPriceUnavailable) {
		t.Fatal("quote freshness was extended from fetch time")
	}
}
func TestStakeDAOAPIRejectsStaleFutureNegativeAndWrongNetworkQuotes(t *testing.T) {
	for _, scenario := range []string{"stale", "future", "negative", "wrong-network", "http"} {
		t.Run(scenario, func(t *testing.T) {
			p := newStakeDAOPrices(nil)
			now := time.Now().Truncate(time.Second)
			p.now = func() time.Time { return now }
			token := stakeDAOAPIBaseTokens[1]
			ts := now.Unix() - 60
			price := 1.0
			key := "ethereum:" + strings.ToLower(token.Hex())
			status := 200
			switch scenario {
			case "stale":
				ts -= 3600
			case "future":
				ts += 3600
			case "negative":
				price = -1
			case "wrong-network":
				key = "arbitrum:" + strings.ToLower(token.Hex())
			case "http":
				status = 429
			}
			p.api = prices.NewLlamaSource(&http.Client{Transport: stakeDAOTestTransport(func(*http.Request) (*http.Response, error) {
				body, _ := json.Marshal(map[string]any{"coins": map[string]any{key: map[string]any{"price": price, "timestamp": ts}}})
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
			})})
			_, _ = p.fetchAPIPrices(context.Background(), 1, []common.Address{token}, stakeDAOAPIPolicy{now: p.now, allowCurrent: true})
			if _, err := p.GetTokenPrice(context.Background(), token, 1); !errors.Is(err, prices.ErrPriceUnavailable) {
				t.Fatal("invalid API quote became available")
			}
		})
	}
}
func TestStakeDAOAPIDependencyIsDeduplicatedAcrossConcurrentResolvers(t *testing.T) {
	p := newStakeDAOPrices(nil)
	now := time.Now().Truncate(time.Second)
	var calls atomic.Int32
	p.api = prices.NewLlamaSource(&http.Client{Transport: stakeDAOTestTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		coins := map[string]any{}
		for _, a := range stakeDAOAPIBaseTokens {
			coins["ethereum:"+strings.ToLower(a.Hex())] = map[string]any{"price": 1, "timestamp": now.Unix()}
		}
		body, _ := json.Marshal(map[string]any{"coins": coins})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
	})})
	cycle := &stakeDAOAPICycle{ctx: context.Background(), chainID: 1, snapshot: prices.Snapshot{Caller: stakeDAOPriceCaller(func(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
		return nil, errors.New("no onchain source")
	}), Block: 123, Timestamp: uint64(now.Unix())}}
	ctx := context.WithValue(context.WithValue(context.Background(), stakeDAOAPICycleKey{}, cycle), stakeDAOAPIFetchKey{}, true)
	var wg sync.WaitGroup
	for range 8 {
		for _, token := range stakeDAOAPIBaseTokens {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, found, err := p.Get(ctx, prices.TokenKey{ChainID: 1, Address: token})
				if err != nil || !found {
					t.Error("dependency missing", err)
				}
			}()
		}
	}
	wg.Wait()
	if calls.Load() != int32(len(stakeDAOAPIBaseTokens)) {
		t.Fatal("duplicated dependency HTTP requests", calls.Load())
	}
}
func TestStakeDAOAPIStatusAppearsInPriceResolution(t *testing.T) {
	p := newStakeDAOPrices(nil)
	now := time.Now().Truncate(time.Second)
	token := stakeDAOAPIBaseTokens[0]
	p.api = prices.NewLlamaSource(&http.Client{Transport: stakeDAOTestTransport(func(*http.Request) (*http.Response, error) {
		body, _ := json.Marshal(map[string]any{"coins": map[string]any{"ethereum:" + strings.ToLower(token.Hex()): map[string]any{"price": 1, "timestamp": now.Unix() - 60}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
	})})
	service := &StakeDAOService{prices: p, chainID: 1, snapshotTime: uint64(now.Unix()), client: &parallelBatchProbe{call: func(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
		return nil, errors.New("unexpected RPC")
	}}}
	// Contracts fail first; the exact-address HTTP fallback succeeds.
	report, err := service.resolvePoolPrices(context.Background(), 123, []common.Address{token}, 1, true)
	if err != nil || report.Available != 1 || len(report.APIPrices) != 1 {
		t.Fatalf("API evidence absent: %+v %v", report, err)
	}
	var found bool
	for _, check := range report.APIPrices {
		if check.Token == token {
			found = check.Status == "available" && check.UpdatedAt != nil && check.Source == "defillama_current"
		}
	}
	if !found {
		t.Fatal("accepted API quote lacks original provenance")
	}
}

func newStakeDAOAPILPFixture(t *testing.T, age time.Duration) (*stakeDAOPrices, common.Address, prices.Snapshot) {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	ousd := stakeDAOAPIBaseTokens[0]
	usdc := common.HexToAddress("0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48")
	lp := common.HexToAddress("0x7777777777777777777777777777777777777777")
	memory := prices.NewMemoryStore()
	_ = memory.Set(context.Background(), prices.TokenKey{ChainID: 1, Address: usdc}, prices.Quote{USD: decimal.NewFromInt(1), UpdatedAt: now.Add(-time.Minute), Source: "chainlink_usd"})
	p := newStakeDAOPrices(prices.NewTokenPriceService(memory, nil))
	p.api = prices.NewLlamaSource(&http.Client{Transport: stakeDAOTestTransport(func(*http.Request) (*http.Response, error) {
		body, _ := json.Marshal(map[string]any{"coins": map[string]any{"ethereum:" + strings.ToLower(ousd.Hex()): map[string]any{"price": 0.98, "timestamp": now.Add(-age).Unix()}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
	})})
	methods, err := abi.JSON(strings.NewReader(`[
 {"type":"function","name":"getFeed","inputs":[{"type":"address"},{"type":"address"}],"outputs":[{"type":"address"}]},
 {"type":"function","name":"get_implementation_address","inputs":[{"type":"address"}],"outputs":[{"type":"address"}]},
 {"type":"function","name":"is_meta","inputs":[{"type":"address"}],"outputs":[{"type":"bool"}]},
 {"type":"function","name":"N_COINS","inputs":[],"outputs":[{"type":"uint256"}]},
 {"type":"function","name":"totalSupply","inputs":[],"outputs":[{"type":"uint256"}]},
 {"type":"function","name":"decimals","inputs":[],"outputs":[{"type":"uint8"}]},
 {"type":"function","name":"coins","inputs":[{"type":"uint256"}],"outputs":[{"type":"address"}]},
 {"type":"function","name":"balances","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]}
 ]`))
	if err != nil {
		t.Fatal(err)
	}
	units := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	caller := stakeDAOPriceCaller(func(_ context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error) {
		if block.Uint64() != 123 {
			t.Error("snapshot block changed")
		}
		m, err := methods.MethodById(msg.Data[:4])
		if err != nil {
			return nil, err
		}
		args, err := m.Inputs.Unpack(msg.Data[4:])
		if err != nil {
			return nil, err
		}
		switch m.Name {
		case "getFeed":
			return nil, priceRevertError{}
		case "get_implementation_address":
			return m.Outputs.Pack(common.HexToAddress("0x123"))
		case "is_meta":
			return m.Outputs.Pack(false)
		case "N_COINS":
			return m.Outputs.Pack(big.NewInt(2))
		case "totalSupply":
			return m.Outputs.Pack(new(big.Int).Mul(big.NewInt(200), units))
		case "decimals":
			if *msg.To == usdc {
				return m.Outputs.Pack(uint8(6))
			}
			return m.Outputs.Pack(uint8(18))
		case "coins":
			if args[0].(*big.Int).Sign() == 0 {
				return m.Outputs.Pack(ousd)
			}
			return m.Outputs.Pack(usdc)
		case "balances":
			if args[0].(*big.Int).Sign() == 0 {
				return m.Outputs.Pack(new(big.Int).Mul(big.NewInt(100), units))
			}
			return m.Outputs.Pack(big.NewInt(100000000))
		}
		return nil, errors.New("unexpected contract read")
	})
	return p, lp, prices.Snapshot{Caller: caller, Block: 123, Timestamp: uint64(now.Unix())}
}
func TestStakeDAOAPIBaseQuoteValuesCurveLPThroughExistingNAV(t *testing.T) {
	p, lp, snapshot := newStakeDAOAPILPFixture(t, time.Minute)
	err := p.EnsurePricesAt(context.Background(), 1, []common.Address{lp}, snapshot)
	q, quoteErr := p.GetTokenQuote(context.Background(), lp, 1)
	if err != nil || quoteErr != nil || !q.USD.Equal(decimal.RequireFromString("0.99")) || q.BlockNumber != 123 || q.Source != "curve_stableswap_ng_nav" || len(q.Components) != 2 || q.ValidUntil.After(time.Unix(int64(snapshot.Timestamp), 0).Add(14*time.Minute)) {
		t.Fatalf("API component not used by LP NAV: %+v %v %v", q, err, quoteErr)
	}
}

func TestStakeDAOAPIUnavailableOrStaleUsesContractFallback(t *testing.T) {
	for _, stale := range []bool{false, true} {
		_, fixture := newPoolFixture(t)
		methods, err := abi.JSON(strings.NewReader(coldOracleABI))
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().Truncate(time.Second)
		caller := &coldPriceRPC{fixtureRPC: fixture, methods: methods, timestamp: uint64(now.Unix())}
		token := stakeDAOAPIBaseTokens[0]
		p := newStakeDAOPrices(nil)
		p.api = prices.NewLlamaSource(&http.Client{Transport: stakeDAOTestTransport(func(*http.Request) (*http.Response, error) {
			status := 503
			body := "{}"
			if stale {
				status = 200
				raw, _ := json.Marshal(map[string]any{"coins": map[string]any{"ethereum:" + strings.ToLower(token.Hex()): map[string]any{"price": 0.01, "timestamp": now.Unix() - 3601}}})
				body = string(raw)
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
		})})
		if err := p.EnsurePricesAt(context.Background(), 1, []common.Address{token}, prices.Snapshot{Caller: caller, Block: fixture.latest, Timestamp: uint64(now.Unix())}); err != nil {
			t.Fatal(err)
		}
		q, err := p.GetTokenQuote(context.Background(), token, 1)
		if err != nil || !q.USD.Equal(decimal.NewFromInt(2)) || q.Source != "chainlink_usd" || caller.calls.Load() == 0 {
			t.Fatalf("API failure lost contract fallback or fabricated a price: %+v %v", q, err)
		}
	}
}
