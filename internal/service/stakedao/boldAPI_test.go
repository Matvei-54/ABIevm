package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

func boldAPITestSource(t *testing.T, c *boldConfirmationFixture, p *stakeDAOPrices, age time.Duration, scenario string) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	p.api = prices.NewLlamaSource(&http.Client{Transport: stakeDAOTestTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		c.mu.Lock()
		onchainReads := len(c.priceBlocks)
		c.mu.Unlock()
		if onchainReads == 0 {
			t.Error("API ran before onchain price attempt")
		}
		if req.URL.Path != "/prices/current/ethereum:"+strings.ToLower(boldRouteToken.Hex()) {
			t.Error("BOLD request included another token or network", req.URL.Path)
		}
		deadline, ok := req.Context().Deadline()
		if !ok || time.Until(deadline) > boldAPITimeout {
			t.Error("missing bounded HTTP timeout")
		}
		key := "ethereum:" + strings.ToLower(boldRouteToken.Hex())
		ts, price, status := int64(c.stamp)-int64(age/time.Second), 1.02, 200
		switch scenario {
		case "wrong-address":
			key = "ethereum:0x0000000000000000000000000000000000000001"
		case "wrong-network":
			key = "arbitrum:" + strings.ToLower(boldRouteToken.Hex())
		case "negative":
			price = -1
		case "zero":
			price = 0
		case "no-time":
			ts = 0
		case "http":
			status = 429
		case "canceled":
			<-req.Context().Done()
			return nil, req.Context().Err()
		case "malformed":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("broken JSON")), Header: http.Header{}}, nil
		}
		body, _ := json.Marshal(map[string]any{"coins": map[string]any{key: map[string]any{"price": price, "timestamp": ts}}})
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
	})})
	return &calls
}

func TestBOLDAPIFallbackValuesRealLPNAVAndPreservesOriginalTime(t *testing.T) {
	for _, age := range []time.Duration{45 * time.Minute, 59 * time.Minute} {
		t.Run(age.String(), func(t *testing.T) {
			c := newBOLDConfirmationFixture()
			now := time.Unix(int64(c.stamp), 0)
			p := newStakeDAOPrices(nil)
			p.now = func() time.Time { return now }
			calls := boldAPITestSource(t, c, p, age, "")
			var checks []dto.APIPriceCheck
			ctx := context.WithValue(context.Background(), stakeDAOPriceEvidenceKey{}, func(v dto.APIPriceCheck) { checks = append(checks, v) })
			snapshot := prices.Snapshot{Caller: c, Block: c.end, Timestamp: c.stamp, Workers: 4}
			if err := p.EnsurePricesAt(ctx, 1, []common.Address{boldYieldAsset, boldRouteToken, boldYieldAsset}, snapshot); err != nil {
				t.Fatal(err)
			}
			q, err := p.GetTokenQuote(ctx, boldRouteToken, 1)
			if err != nil || q.Source != stakeDAOAPISource || q.BlockNumber != 0 || q.SourceContract != (common.Address{}) ||
				!q.USD.Equal(decimal.RequireFromString("1.02")) || !q.UpdatedAt.Equal(now.Add(-age)) || !q.ValidUntil.Equal(now.Add(time.Hour-age)) {
				t.Fatal("original API quote lost", q, err)
			}
			lp, err := p.GetTokenQuote(ctx, boldYieldAsset, 1)
			if err != nil || lp.Source != "curve_stableswap_ng_nav" || !lp.USD.Equal(decimal.RequireFromString("1.01")) || lp.BlockNumber != c.end ||
				lp.ValidUntil.After(q.ValidUntil) || !lp.ValidUntil.Equal(now.Add(min(15*time.Minute, time.Hour-age))) {
				t.Fatal("existing LP NAV did not inherit API dependency", lp, err)
			}
			if calls.Load() != 1 || len(checks) != 1 || checks[0].Status != "available" || checks[0].OnchainReason != boldClockRouteRejection ||
				checks[0].FetchedAt == nil || !checks[0].FetchedAt.Equal(now) || checks[0].FreshnessStatus != "delayed" {
				t.Fatal("fallback evidence/deduplication absent", checks, calls.Load())
			}
			c.mu.Lock()
			reads := len(c.priceBlocks)
			c.mu.Unlock()
			if err := p.EnsurePricesAt(ctx, 1, []common.Address{boldYieldAsset, boldRouteToken}, snapshot); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 1 || len(c.priceBlocks) != reads {
				t.Fatal("valid cache reissued network reads")
			}
			s := &StakeDAOService{prices: p, chainID: 1}
			diagnostic := s.quoteDiagnostic(boldRouteToken, q)
			if diagnostic.FetchedAt == nil || !diagnostic.FetchedAt.Equal(now) || !diagnostic.UpdatedAt.Equal(now.Add(-age)) {
				t.Fatal("public diagnostic changed observation time", diagnostic)
			}
			cached := p.cachedAPIPrices(ctx, 1)
			if len(cached) != 1 || cached[0].Status != "cache_hit" || cached[0].FetchedAt == nil || cached[0].OnchainReason != boldClockRouteRejection {
				t.Fatal("cached source metadata lost", cached)
			}
			p.now = func() time.Time { return q.ValidUntil }
			if _, err := p.GetTokenQuote(ctx, boldRouteToken, 1); err == nil {
				t.Fatal("API observation lifetime was extended")
			}
			if _, err := p.GetTokenQuote(ctx, boldYieldAsset, 1); err == nil {
				t.Fatal("LP remained valid after dependency deadline")
			}
		})
	}
}

func TestBOLDAPIRejectsInvalidResponsesAndKeepsOnchainReason(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
	}{
		{"expired", time.Hour}, {"future", -2 * time.Minute}, {"wrong-address", time.Minute}, {"wrong-network", time.Minute},
		{"negative", time.Minute}, {"zero", time.Minute}, {"no-time", time.Minute}, {"http", time.Minute}, {"malformed", time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newBOLDConfirmationFixture()
			p := newStakeDAOPrices(nil)
			calls := boldAPITestSource(t, c, p, tc.age, tc.name)
			var checks []dto.APIPriceCheck
			ctx := context.WithValue(context.Background(), stakeDAOPriceEvidenceKey{}, func(v dto.APIPriceCheck) { checks = append(checks, v) })
			err := p.EnsurePricesAt(ctx, 1, []common.Address{boldRouteToken}, prices.Snapshot{Caller: c, Block: c.end, Timestamp: c.stamp})
			if err == nil || calls.Load() != 1 || len(checks) != 1 || checks[0].Status != "unavailable" || checks[0].OnchainReason != boldClockRouteRejection {
				t.Fatal("invalid API response not rejected", err, checks)
			}
			if _, err := p.GetTokenQuote(ctx, boldRouteToken, 1); !errors.Is(err, prices.ErrPriceUnavailable) {
				t.Fatal("invalid quote entered public cache", err)
			}
		})
	}
}

func TestBOLDAPIFreshOnchainQuoteNeverCallsHTTP(t *testing.T) {
	c := newBOLDConfirmationFixture()
	c.curveAge = 3600
	p := newStakeDAOPrices(nil)
	calls := boldAPITestSource(t, c, p, time.Minute, "")
	if err := p.EnsurePricesAt(context.Background(), 1, []common.Address{boldRouteToken, boldYieldAsset}, prices.Snapshot{Caller: c, Block: c.end, Timestamp: c.stamp, Workers: 2}); err != nil {
		t.Fatal(err)
	}
	q, err := p.GetTokenQuote(context.Background(), boldRouteToken, 1)
	if err != nil || q.Source != "curve_ema_usd" || calls.Load() != 0 {
		t.Fatal("onchain route lost priority", q, err, calls.Load())
	}
}

func TestBOLDAPIStrictSnapshotNeverFetchesOrUsesCurrentQuote(t *testing.T) {
	c := newBOLDConfirmationFixture()
	p := newStakeDAOSnapshotPrices(c.stamp)
	calls := boldAPITestSource(t, c, p, time.Minute, "") // Even if HTTP is accidentally configured.
	q := prices.Quote{USD: decimal.NewFromInt(1), Source: stakeDAOAPISource, UpdatedAt: time.Unix(int64(c.stamp-60), 0), ValidUntil: time.Unix(int64(c.stamp+3540), 0)}
	_ = p.PriceCache.Set(context.Background(), prices.TokenKey{ChainID: 1, Address: boldRouteToken}, q)
	if err := p.EnsurePricesAt(context.Background(), 1, []common.Address{boldRouteToken}, prices.Snapshot{Caller: c, Block: c.end, Timestamp: c.stamp}); err == nil || calls.Load() != 0 {
		t.Fatal("strict request used current HTTP", err, calls.Load())
	}
	if _, err := p.GetTokenQuote(context.Background(), boldRouteToken, 1); err == nil {
		t.Fatal("strict request used injected current quote")
	}
}

func TestBOLDAPICurrentQuoteAfterPreparationOnlyInManualMode(t *testing.T) {
	for _, manual := range []bool{false, true} {
		c := newBOLDConfirmationFixture()
		p := newStakeDAOPrices(nil)
		p.allowCurrentAPI = manual
		boldAPITestSource(t, c, p, 0, "")
		err := p.EnsurePricesAt(context.Background(), 1, []common.Address{boldRouteToken}, prices.Snapshot{Caller: c, Block: c.end, Timestamp: c.stamp - 120})
		if (err == nil) != manual {
			t.Fatal("unexpected post-preparation API policy", manual, err)
		}
	}
}

func TestBOLDAPICacheReadDoesNotFetchAndCancellationIsBounded(t *testing.T) {
	c := newBOLDConfirmationFixture()
	p := newStakeDAOPrices(nil)
	calls := boldAPITestSource(t, c, p, time.Minute, "canceled")
	if _, err := p.GetTokenQuote(context.Background(), boldRouteToken, 1); err == nil || calls.Load() != 0 {
		t.Fatal("cache read made network request")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := p.EnsurePricesAt(ctx, 1, []common.Address{boldRouteToken}, prices.Snapshot{Caller: c, Block: c.end, Timestamp: c.stamp}); err == nil {
		t.Fatal("canceled fallback succeeded")
	}
	if _, found, _ := p.PriceCache.Get(context.Background(), prices.TokenKey{ChainID: 1, Address: boldRouteToken}); found {
		t.Fatal("canceled fallback installed a quote")
	}
}

func TestBOLDAPICalculationProducesTVLAndAPRWithoutUniswapScan(t *testing.T) {
	s, f := newPoolFixture(t)
	c := newBOLDConfirmationFixture()
	c.stakeDAORPC, c.end = f, f.latest
	f.headerTime, f.fullPrimary = c.stamp, true
	f.vaults[boldRouteGauge], f.assets[boldRouteGauge] = boldYieldVault, boldYieldAsset
	s.dial = func(context.Context, string) (stakeDAORPC, error) { return c, nil }
	prepared, err := s.PrepareCalculation(context.Background(), "ethereum", CalculationOptions{Gauges: []common.Address{boldRouteGauge}})
	if err != nil {
		t.Fatal(err)
	}
	e, _ := s.calculations.get("ethereum", prepared.CalculationID)
	calls := boldAPITestSource(t, c, e.prices, 45*time.Minute, "")
	r, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 8)
	if err != nil {
		t.Fatal(err)
	}
	pool := r.Pools[0]
	if pool.TVL == nil || pool.APR == nil || pool.APRStatus != "available" || calls.Load() != 1 ||
		pool.Diagnostics.BOLDConfirmation != nil || len(c.logQueries) != 0 {
		t.Fatal("fallback not connected to valuation or started Uniswap", r, calls.Load())
	}
	if r.ValuationScope != "fixed_block_with_current_api" || r.Freshness.SnapshotStatus != "fresh" ||
		pool.CurrentFreshness == nil || !pool.CurrentFreshness.CurrentAPRAvailable || !pool.CurrentFreshness.CurrentTVLAvailable {
		t.Fatal("current mixed valuation metadata absent", r.Freshness, pool.CurrentFreshness)
	}
	var found bool
	for _, price := range pool.Diagnostics.Prices {
		if price.Token == boldRouteToken {
			found = price.Source == stakeDAOAPISource && price.BlockNumber == 0 && price.FetchedAt != nil && price.ValidityReference == "wall_clock" &&
				price.UpdatedAt.Unix() == int64(c.stamp)-2700 && price.MaxAgeSeconds == 3600
		}
	}
	if !found || r.PriceResolution == nil || len(r.PriceResolution.APIPrices) != 1 {
		t.Fatal("public API provenance missing", r.PriceResolution)
	}
	for _, task := range r.PriceTasks {
		if task.Token == boldRouteToken && (task.Route != stakeDAOAPISource || task.Status != "available") {
			t.Fatal("root evidence incorrectly claims an onchain BOLD price", task)
		}
	}
}
