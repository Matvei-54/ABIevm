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
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

type stakeDAOTestAPISource func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error)

func (f stakeDAOTestAPISource) Fetch(ctx context.Context, chain int64, tokens []common.Address) (map[common.Address]prices.Quote, error) {
	return f(ctx, chain, tokens)
}

func TestAPIChainSkipsOrFallsBackAccordingToOriginalObservation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	token := stakeDAOAPIBaseTokens[1]
	for _, scenario := range []string{"fresh", "missing", "expired", "future", "negative", "timeout", "after-snapshot"} {
		t.Run(scenario, func(t *testing.T) {
			var order []string
			llama := stakeDAOTestAPISource(func(ctx context.Context, chain int64, tokens []common.Address) (map[common.Address]prices.Quote, error) {
				order = append(order, "llama")
				if chain != 1 || len(tokens) != 1 || tokens[0] != token {
					t.Fatal("wrong token identity", chain, tokens)
				}
				q := prices.Quote{USD: decimal.RequireFromString("0.99"), UpdatedAt: now.Add(-time.Minute)}
				switch scenario {
				case "missing":
					return nil, nil
				case "expired":
					q.UpdatedAt = now.Add(-time.Hour)
				case "future":
					q.UpdatedAt = now.Add(2 * time.Minute)
				case "negative":
					q.USD = decimal.NewFromInt(-1)
				case "timeout":
					return nil, context.DeadlineExceeded
				case "after-snapshot":
					q.UpdatedAt = now
				}
				return map[common.Address]prices.Quote{token: q}, nil
			})
			gecko := stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
				order = append(order, "gecko")
				return map[common.Address]prices.Quote{token: {USD: decimal.RequireFromString("1.001"), UpdatedAt: now.Add(-45 * time.Minute)}}, nil
			})
			p := newStakeDAOPrices(nil)
			p.now = func() time.Time { return now }
			p.api = &stakeDAOAPIChain{[]stakeDAOAPIProvider{{stakeDAOAPISource, llama}, {stakeDAOCoinGeckoSource, gecko}}}
			var checks []dto.APIPriceCheck
			ctx := context.WithValue(context.Background(), stakeDAOPriceEvidenceKey{}, func(c dto.APIPriceCheck) { checks = append(checks, c) })
			snapshot := prices.Snapshot{Timestamp: uint64(now.Add(-2 * time.Minute).Unix())}
			quotes, err := p.fetchAPIPrices(ctx, 1, []common.Address{token}, stakeDAOAPIPolicy{p.now, snapshot, false, "onchain_rejected"})
			q := quotes[token]
			if err != nil || len(quotes) != 1 || q.BlockNumber != 0 || q.SourceContract != (common.Address{}) {
				t.Fatal("fallback unavailable", quotes, err)
			}
			if scenario == "fresh" {
				if len(order) != 1 || q.Source != stakeDAOAPISource || len(checks) != 1 {
					t.Fatal("unnecessary fallback", order, checks)
				}
			} else {
				if strings.Join(order, ",") != "llama,gecko" || q.Source != stakeDAOCoinGeckoSource || len(checks) != 2 || checks[0].Status != "unavailable" || checks[1].Status != "available" {
					t.Fatal("wrong provider order/evidence", order, checks)
				}
				if !q.UpdatedAt.Equal(now.Add(-45*time.Minute)) || !q.ValidUntil.Equal(now.Add(15*time.Minute)) || checks[1].FetchedAt == nil || !checks[1].FetchedAt.Equal(now) {
					t.Fatal("observation clock rewritten", q, checks)
				}
				p.now = func() time.Time { return now.Add(16 * time.Minute) }
				if _, err := p.GetTokenQuote(ctx, token, 1); err == nil {
					t.Fatal("provider quote lifetime extended")
				}
			}
			// The continuation report must retain the rejected first source too.
			report := calculationPriceReport(nil, nil, &dto.StakeDAOPriceResolution{APIPrices: checks})
			if len(report.APIPrices) != len(checks) {
				t.Fatal("provider evidence overwritten", report.APIPrices)
			}
		})
	}
}

func TestCoinGeckoChecksExactContractNetworkAndSourceTimestamp(t *testing.T) {
	token := stakeDAOAPIBaseTokens[1]
	now := time.Now().UTC().Truncate(time.Second)
	for _, scenario := range []string{"valid", "wrong-address", "ticker", "missing-time", "future", "stale", "zero", "negative", "wrong-network", "rate-limit", "malformed"} {
		t.Run(scenario, func(t *testing.T) {
			var calls int
			client := &http.Client{Transport: stakeDAOTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Path != "/api/v3/simple/token_price/ethereum" || req.URL.Query().Get("contract_addresses") != strings.ToLower(token.Hex()) || req.URL.Query().Get("include_last_updated_at") != "true" || req.URL.Query().Get("vs_currencies") != "usd" || req.Header.Get("x-cg-demo-api-key") != "test-secret" || strings.Contains(req.URL.String(), "test-secret") {
					t.Error("incorrect request identity/credentials", req.URL.Path)
				}
				key, value, stamp, status := strings.ToLower(token.Hex()), "1.002", now.Add(-time.Minute).Unix(), 200
				switch scenario {
				case "wrong-address":
					key = "0x0000000000000000000000000000000000000001"
				case "ticker":
					key = "vusd"
				case "missing-time":
					stamp = 0
				case "future":
					stamp = now.Add(2 * time.Minute).Unix()
				case "stale":
					stamp = now.Add(-time.Hour).Unix()
				case "zero":
					value = "0"
				case "negative":
					value = "-1"
				case "rate-limit":
					status = 429
				case "malformed":
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("broken JSON"))}, nil
				}
				body, _ := json.Marshal(map[string]any{key: map[string]any{"usd": json.Number(value), "last_updated_at": stamp}})
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			})}
			source := &stakeDAOCoinGecko{client: client, baseURL: "https://api.coingecko.com/api/v3", header: "x-cg-demo-api-key", apiKey: "test-secret"}
			p := newStakeDAOPrices(nil)
			p.now = func() time.Time { return now }
			p.api = &stakeDAOAPIChain{[]stakeDAOAPIProvider{{stakeDAOCoinGeckoSource, source}}}
			chainID := int64(1)
			if scenario == "wrong-network" {
				chainID = 42161
			}
			_, _ = p.fetchAPIPrices(context.Background(), chainID, []common.Address{token}, stakeDAOAPIPolicy{now: p.now, allowCurrent: true})
			q, err := p.GetTokenQuote(context.Background(), token, 1)
			if scenario == "valid" {
				if err != nil || q.Source != stakeDAOCoinGeckoSource || !q.USD.Equal(decimal.RequireFromString("1.002")) || !q.UpdatedAt.Equal(now.Add(-time.Minute)) {
					t.Fatal("valid quote rejected", q, err)
				}
			} else if err == nil {
				t.Fatal("invalid quote entered cache", scenario, q)
			}
			if scenario == "wrong-network" && calls != 0 {
				t.Fatal("wrong network requested HTTP")
			}
		})
	}
}

func TestAPIFallbackForStaleMSEMAKeepsRejectionAndSelectedRoute(t *testing.T) {
	for _, index := range []int{0, 1} {
		t.Run(stakeDAOEMARoutes[index].token.Hex(), func(t *testing.T) {
			p, fixture := newEMAFixture(t, false)
			token := stakeDAOEMARoutes[index].token
			fixture.override = func(_ common.Address, method string, _ []any) ([]any, error, bool) {
				if method == "ma_last_time" {
					return []any{big.NewInt(int64(fixture.snapshot.Timestamp) - 14580)}, nil, true
				}
				return nil, nil, false
			}
			now := time.Unix(int64(fixture.snapshot.Timestamp), 0)
			p.now = func() time.Time { return now }
			var calls atomic.Int32
			p.api = &stakeDAOAPIChain{[]stakeDAOAPIProvider{
				{stakeDAOAPISource, stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
					if fixture.count() == 0 {
						t.Error("HTTP attempted before EMA")
					}
					calls.Add(1)
					return map[common.Address]prices.Quote{token: {USD: decimal.NewFromInt(1), UpdatedAt: now.Add(-time.Hour)}}, nil
				})},
				{stakeDAOCoinGeckoSource, stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
					calls.Add(1)
					return map[common.Address]prices.Quote{token: {USD: decimal.RequireFromString("0.98"), UpdatedAt: now.Add(-time.Minute)}}, nil
				})},
			}}
			_, rpcFixture := newPoolFixture(t)
			s := &StakeDAOService{prices: p, client: &emaServiceFixture{fixtureRPC: rpcFixture, ema: fixture}, chainID: 1, snapshotTime: fixture.snapshot.Timestamp}
			report, err := s.resolvePoolPrices(context.Background(), fixture.snapshot.Block, []common.Address{token}, 4, true)
			if err != nil || report.Available != 1 || len(report.EMARoutes) != 1 || report.EMARoutes[0].Reason != "ema_observation_invalid_or_stale" || report.Tokens[0].Route != stakeDAOCoinGeckoSource || report.Tokens[0].Status != "available" || len(report.APIPrices) != 2 || report.APIPrices[1].OnchainReason != "ema_observation_invalid_or_stale" {
				t.Fatal("fallback hid EMA rejection or selected route", report, err)
			}
			q, err := p.GetTokenQuote(context.Background(), token, 1)
			if err != nil || q.Source != stakeDAOCoinGeckoSource {
				t.Fatal("EMA cache hid API fallback", q, err)
			}
			if _, err := s.resolvePoolPrices(context.Background(), fixture.snapshot.Block, []common.Address{token}, 4, true); err != nil || calls.Load() != 2 {
				t.Fatal("warm quote fetched again", err, calls.Load())
			}
		})
	}
}

func TestAPIFallbackCoinGeckoValuesLPAndExpiresWithComponent(t *testing.T) {
	p, lp, snapshot := newStakeDAOAPILPFixture(t, time.Hour)
	now := time.Unix(int64(snapshot.Timestamp), 0)
	llama := p.api
	token := stakeDAOAPIBaseTokens[0]
	p.api = &stakeDAOAPIChain{[]stakeDAOAPIProvider{{stakeDAOAPISource, llama}, {stakeDAOCoinGeckoSource, stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
		return map[common.Address]prices.Quote{token: {USD: decimal.RequireFromString("0.96"), UpdatedAt: now.Add(-59 * time.Minute)}}, nil
	})}}}
	if err := p.EnsurePricesAt(context.Background(), 1, []common.Address{lp}, snapshot); err != nil {
		t.Fatal(err)
	}
	q, err := p.GetTokenQuote(context.Background(), lp, 1)
	if err != nil || !q.USD.Equal(decimal.RequireFromString("0.98")) || !q.ValidUntil.Equal(now.Add(time.Minute)) {
		t.Fatal("LP ignored provider/dependency", q, err)
	}
	p.now = func() time.Time { return now.Add(2 * time.Minute) }
	if _, err := p.GetTokenQuote(context.Background(), lp, 1); err == nil {
		t.Fatal("LP outlived API component")
	}
}

func TestAPIFallbackOnchainWinsBeforeAnyHTTP(t *testing.T) {
	_, fixture := newPoolFixture(t)
	methods, _ := abi.JSON(strings.NewReader(coldOracleABI))
	now := time.Now().UTC().Truncate(time.Second)
	caller := &coldPriceRPC{fixtureRPC: fixture, methods: methods, timestamp: uint64(now.Unix())}
	p := newStakeDAOPrices(nil)
	p.api = stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
		t.Error("HTTP bypassed valid contracts")
		return nil, errors.New("unexpected HTTP")
	})
	token := stakeDAOAPIBaseTokens[1]
	if err := p.EnsurePricesAt(context.Background(), 1, []common.Address{token}, prices.Snapshot{Caller: caller, Block: fixture.latest, Timestamp: uint64(now.Unix())}); err != nil {
		t.Fatal(err)
	}
	q, err := p.GetTokenQuote(context.Background(), token, 1)
	if err != nil || q.Source != "chainlink_usd" {
		t.Fatal("onchain route lost", q, err)
	}
}

func TestAPIFallbackConcurrentDependenciesShareOneAttempt(t *testing.T) {
	p := newStakeDAOPrices(nil)
	now := time.Now().UTC().Truncate(time.Second)
	token := stakeDAOAPIBaseTokens[1]
	var rpc, llama, gecko atomic.Int32
	caller := stakeDAOPriceCaller(func(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
		rpc.Add(1)
		return nil, errors.New("no onchain price")
	})
	p.api = &stakeDAOAPIChain{[]stakeDAOAPIProvider{
		{stakeDAOAPISource, stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
			llama.Add(1)
			return nil, nil
		})},
		{stakeDAOCoinGeckoSource, stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
			gecko.Add(1)
			return map[common.Address]prices.Quote{token: {USD: decimal.NewFromInt(1), UpdatedAt: now}}, nil
		})},
	}}
	cycle := &stakeDAOAPICycle{snapshot: prices.Snapshot{Caller: caller, Block: 123, Timestamp: uint64(now.Unix())}}
	ctx := context.WithValue(context.WithValue(context.Background(), stakeDAOAPICycleKey{}, cycle), stakeDAOAPIFetchKey{}, true)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, found, err := p.Get(ctx, prices.TokenKey{ChainID: 1, Address: token}); !found || err != nil {
				t.Error("shared fallback failed", err)
			}
		}()
	}
	wg.Wait()
	if llama.Load() != 1 || gecko.Load() != 1 || rpc.Load() != 1 {
		t.Fatal("duplicate source attempts", rpc.Load(), llama.Load(), gecko.Load())
	}
}

func TestAPIFallbackCoinGeckoFixedLPKeepsAPIWallClockAndExactObservation(t *testing.T) {
	c := newBOLDConfirmationFixture()
	p := newStakeDAOCalculationPrices(c.end, c.stamp, false)
	now := time.Unix(int64(c.stamp), 0)
	p.now = func() time.Time { return now }
	var calls atomic.Int32
	p.api = &stakeDAOAPIChain{[]stakeDAOAPIProvider{
		{stakeDAOAPISource, stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
			return nil, nil
		})},
		{stakeDAOCoinGeckoSource, stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
			calls.Add(1)
			return map[common.Address]prices.Quote{boldRouteToken: {USD: decimal.RequireFromString("1.02"), UpdatedAt: now.Add(-time.Minute)}}, nil
		})},
	}}
	snapshot := prices.Snapshot{Caller: c, Block: c.end, Timestamp: c.stamp}
	ctx := context.Background()
	if err := p.EnsurePricesAt(ctx, 1, []common.Address{boldYieldAsset}, snapshot); err != nil {
		t.Fatal(err)
	}
	lp, err := p.GetTokenQuote(ctx, boldYieldAsset, 1)
	if err != nil || !lp.USD.Equal(decimal.RequireFromString("1.01")) {
		t.Fatal("fixed LP unavailable", lp, err)
	}
	key := prices.TokenKey{ChainID: 1, Address: boldYieldAsset}
	record, ok := p.fixedRecord(key, lp)
	if !ok || len(record.api) != 1 || record.api[0].quote.Source != stakeDAOCoinGeckoSource {
		t.Fatal("provider dependency not tracked", record)
	}
	api := record.api[0].quote
	now = now.Add(20 * time.Minute)
	if cached, err := p.GetTokenQuote(ctx, boldYieldAsset, 1); err != nil || !sameFixedQuote(lp, cached) {
		t.Fatal("fixed LP disappeared after 15 minutes", cached, err)
	}
	now = api.ValidUntil
	if _, err := p.GetTokenQuote(ctx, boldYieldAsset, 1); err == nil {
		t.Fatal("fixed LP outlived API source")
	}
	if err := p.EnsurePricesAt(ctx, 1, []common.Address{boldRouteToken}, snapshot); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GetTokenQuote(ctx, boldYieldAsset, 1); err == nil {
		t.Fatal("new quote silently revived old LP")
	}
	if err := p.EnsurePricesAt(ctx, 1, []common.Address{boldYieldAsset}, snapshot); err != nil {
		t.Fatal(err)
	}
	revalued, err := p.GetTokenQuote(ctx, boldYieldAsset, 1)
	updated, _ := p.fixedRecord(key, revalued)
	if err != nil || !revalued.USD.Equal(lp.USD) || !revalued.UpdatedAt.Equal(lp.UpdatedAt) || len(updated.api) != 1 || !updated.api[0].quote.UpdatedAt.After(api.UpdatedAt) || calls.Load() != 2 {
		t.Fatal("revaluation lost block/API clocks", revalued, updated, err, calls.Load())
	}
}

func TestAPIFallbackStrictIgnoresCoinGeckoEvenIfInjected(t *testing.T) {
	c := newBOLDConfirmationFixture()
	p := newStakeDAOCalculationPrices(c.end, c.stamp, true)
	q := prices.Quote{USD: decimal.NewFromInt(1), Source: stakeDAOCoinGeckoSource, UpdatedAt: time.Unix(int64(c.stamp)-60, 0), ValidUntil: time.Unix(int64(c.stamp)+3540, 0)}
	_ = p.PriceCache.Set(context.Background(), prices.TokenKey{ChainID: 1, Address: boldRouteToken}, q)
	p.api = stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
		t.Error("strict calculation fetched HTTP")
		return nil, nil
	})
	if err := p.EnsurePricesAt(context.Background(), 1, []common.Address{boldRouteToken}, prices.Snapshot{Caller: c, Block: c.end, Timestamp: c.stamp}); err == nil {
		t.Fatal("strict calculation accepted current API")
	}
	if _, err := p.GetTokenQuote(context.Background(), boldRouteToken, 1); err == nil {
		t.Fatal("strict cache admitted CoinGecko")
	}
}

func TestAPIFallbackCallerCancellationDoesNotFetchNextSource(t *testing.T) {
	p := newStakeDAOPrices(nil)
	token := stakeDAOAPIBaseTokens[1]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.api = &stakeDAOAPIChain{[]stakeDAOAPIProvider{
		{stakeDAOAPISource, stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
			cancel()
			return nil, context.Canceled
		})},
		{stakeDAOCoinGeckoSource, stakeDAOTestAPISource(func(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
			t.Error("second source ran after cancellation")
			return nil, nil
		})},
	}}
	if _, err := p.fetchAPIPrices(ctx, 1, []common.Address{token}, stakeDAOAPIPolicy{now: time.Now, allowCurrent: true}); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation lost", err)
	}
	if _, err := p.GetTokenQuote(context.Background(), token, 1); err == nil {
		t.Fatal("canceled fetch populated cache")
	}
}
