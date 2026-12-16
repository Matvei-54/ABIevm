package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

func TestStakeDAOHourlyAPIPolicyAcceptsReportedAgesWithOriginalProvenance(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	p := newStakeDAOPrices(nil)
	p.now = func() time.Time { return now }
	ages := []time.Duration{30 * time.Minute, 45 * time.Minute, 30 * time.Minute, 45 * time.Minute}
	p.api = prices.NewLlamaSource(&http.Client{Transport: stakeDAOTestTransport(func(*http.Request) (*http.Response, error) {
		coins := map[string]any{}
		for i, token := range stakeDAOAPIBaseTokens {
			coins["ethereum:"+strings.ToLower(token.Hex())] = map[string]any{"price": 1.01, "timestamp": now.Add(-ages[i]).Unix()}
		}
		body, _ := json.Marshal(map[string]any{"coins": coins})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
	})})
	snapshot := prices.Snapshot{Caller: stakeDAOPriceCaller(func(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
		t.Error("accepted API root tried contract fallback")
		return nil, errors.New("unexpected RPC")
	}), Block: 123, Timestamp: uint64(now.Unix()), Workers: 8}
	if err := p.EnsurePricesAt(context.Background(), 1, stakeDAOAPIBaseTokens, snapshot); err != nil {
		t.Fatal(err)
	}
	checks := p.cachedAPIPrices(context.Background(), 1)
	if len(checks) != 4 {
		t.Fatalf("delayed prices rejected by a downstream 15-minute check: %+v", checks)
	}
	for i, token := range stakeDAOAPIBaseTokens {
		q, err := p.GetTokenQuote(context.Background(), token, 1)
		raw, found, _ := p.PriceCache.Get(context.Background(), prices.TokenKey{ChainID: 1, Address: token})
		original := now.Add(-ages[i])
		deadline := original.Add(time.Hour)
		if err != nil || !found || !q.UpdatedAt.Equal(original) || !raw.UpdatedAt.Equal(original) || !q.ValidUntil.Equal(deadline) || q.Source != stakeDAOAPISource || q.BlockNumber != 0 {
			t.Fatalf("original source time or hard deadline changed: token=%s quote=%+v raw=%+v err=%v", token, q, raw, err)
		}
		check := checks[i]
		if check.FreshnessStatus != "delayed" || check.AgeSeconds == nil || *check.AgeSeconds != int64(ages[i]/time.Second) || check.MaxAgeSeconds != 3600 {
			t.Fatalf("missing freshness metadata: %+v", check)
		}
	}
	// Reading the same cache later must not extend its original expiry.
	p.now = func() time.Time { return now.Add(16 * time.Minute) }
	if _, err := p.GetTokenQuote(context.Background(), stakeDAOAPIBaseTokens[1], 1); !errors.Is(err, prices.ErrPriceUnavailable) {
		t.Fatal("expired 45-minute observation remained valid after 16 minutes")
	}
}

func TestStakeDAOHourlyAPIQuoteValuesLPWithoutExtendingItsLifetime(t *testing.T) {
	for _, age := range []time.Duration{45 * time.Minute, 59 * time.Minute} {
		p, lp, snapshot := newStakeDAOAPILPFixture(t, age)
		now := time.Unix(int64(snapshot.Timestamp), 0)
		if err := p.EnsurePricesAt(context.Background(), 1, []common.Address{lp}, snapshot); err != nil {
			t.Fatal("delayed API component did not reach LP valuation", age, err)
		}
		q, err := p.GetTokenQuote(context.Background(), lp, 1)
		api, apiErr := p.GetTokenQuote(context.Background(), stakeDAOAPIBaseTokens[0], 1)
		if err != nil || apiErr != nil || !q.USD.Equal(decimal.RequireFromString("0.99")) || !api.UpdatedAt.Equal(now.Add(-age)) || q.ValidUntil.After(api.ValidUntil) {
			t.Fatalf("invalid LP calculation or source timestamp: lp=%+v component=%+v err=%v %v", q, api, err, apiErr)
		}
		if age == 59*time.Minute {
			if !q.ValidUntil.Equal(now.Add(time.Minute)) {
				t.Fatal("LP deadline exceeded its component's original one-hour bound", q.ValidUntil)
			}
			p.now = func() time.Time { return now.Add(2 * time.Minute) }
			if _, err := p.GetTokenQuote(context.Background(), lp, 1); !errors.Is(err, prices.ErrPriceUnavailable) {
				t.Fatal("LP stayed priced after its API component expired")
			}
		}
	}
}

func TestStakeDAOAPIFreshnessBoundariesAndScope(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	token := stakeDAOAPIBaseTokens[0]
	for _, test := range []struct {
		age    time.Duration
		status string
		valid  bool
	}{
		{14 * time.Minute, "fresh", true}, {15 * time.Minute, "fresh", true}, {15*time.Minute + time.Second, "delayed", true}, {45 * time.Minute, "delayed", true}, {59*time.Minute + 59*time.Second, "delayed", true}, {60 * time.Minute, "expired", false}, {61 * time.Minute, "expired", false}, {-2 * time.Minute, "invalid", false},
	} {
		updated := now.Add(-test.age)
		deadline := updated.Add(time.Hour)
		q := prices.Quote{USD: decimal.NewFromInt(1), UpdatedAt: updated, ValidUntil: deadline, Source: stakeDAOAPISource}
		check := dto.APIPriceCheck{UpdatedAt: &updated, ValidUntil: &deadline}
		annotateAPIFreshness(&check, now)
		if validStakeDAOQuoteFor(prices.TokenKey{ChainID: 1, Address: token}, q, now) != test.valid || check.FreshnessStatus != test.status {
			t.Fatalf("bad freshness boundary age=%s metadata=%+v", test.age, check)
		}
	}
	q := prices.Quote{USD: decimal.NewFromInt(1), UpdatedAt: now.Add(-45 * time.Minute), ValidUntil: now.Add(15 * time.Minute), Source: stakeDAOAPISource}
	if validStakeDAOQuoteFor(prices.TokenKey{ChainID: 1, Address: common.HexToAddress("0x123")}, q, now) || validStakeDAOQuoteFor(prices.TokenKey{ChainID: 42161, Address: token}, q, now) {
		t.Fatal("hourly policy escaped the approved token/network set")
	}
	q.Source = "chainlink_usd"
	if validStakeDAOQuoteFor(prices.TokenKey{ChainID: 1, Address: token}, q, now) {
		t.Fatal("hourly API policy widened an onchain cache")
	}
}
func TestStakeDAOEngineViewCannotInjectCurrentAPIIntoOlderSnapshot(t *testing.T) {
	p := newStakeDAOPrices(nil)
	now := time.Now().Truncate(time.Second)
	token := stakeDAOAPIBaseTokens[0]
	q := prices.Quote{USD: decimal.NewFromInt(1), UpdatedAt: now.Add(-45 * time.Minute), ValidUntil: now.Add(15 * time.Minute), Source: stakeDAOAPISource}
	key := prices.TokenKey{ChainID: 1, Address: token}
	_ = p.PriceCache.Set(context.Background(), key, q)
	cycle := &stakeDAOAPICycle{ctx: context.Background(), chainID: 1, snapshot: prices.Snapshot{Block: 123, Timestamp: uint64(now.Add(-2 * time.Hour).Unix())}}
	ctx := context.WithValue(context.Background(), stakeDAOAPICycleKey{}, cycle)
	_, found, err := (stakeDAOEngineQuotes{prices: p}).Get(ctx, key)
	if err != nil || found {
		t.Fatal("current API observation entered an older snapshot", found, err)
	}
	raw, _, _ := p.PriceCache.Get(context.Background(), key)
	if !raw.UpdatedAt.Equal(q.UpdatedAt) {
		t.Fatal("rejected view altered source observation time")
	}
}

func TestStakeDAOStrictDiagnosticBypassesHourlyAPICache(t *testing.T) {
	s, f := newPoolFixture(t)
	now := time.Now().Truncate(time.Second)
	f.headerTime = uint64(now.Unix())
	gauge, token := common.HexToAddress("0xaa"), stakeDAOAPIBaseTokens[0]
	f.assets[gauge] = token
	provider, ok := s.prices.(*stakeDAOPrices)
	if !ok {
		t.Fatal("missing current-price adapter")
	}
	_ = provider.PriceCache.Set(context.Background(), prices.TokenKey{ChainID: 1, Address: token}, prices.Quote{USD: decimal.NewFromInt(99), UpdatedAt: now.Add(-45 * time.Minute), ValidUntil: now.Add(15 * time.Minute), Source: stakeDAOAPISource})
	provider.api = prices.NewLlamaSource(&http.Client{Transport: stakeDAOTestTransport(func(*http.Request) (*http.Response, error) {
		t.Error("strict snapshot called current API")
		return nil, errors.New("unexpected HTTP")
	})})
	result, err := s.GetGaugeDiagnosticsAt(context.Background(), "ethereum", []common.Address{gauge}, DiagnosticOptions{BlockNumber: f.latest})
	if err != nil || result == nil || !result.StrictPrices || len(result.Pools) != 1 {
		t.Fatalf("strict diagnostics failed: %+v %v", result, err)
	}
	if result.Pools[0].TVL != nil || len(result.PriceResolution.APIPrices) != 0 {
		t.Fatal("strict snapshot used an hourly API quote")
	}
}
