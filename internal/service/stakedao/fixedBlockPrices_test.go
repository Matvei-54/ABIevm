package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

func TestFixedCalculationContinuesPendingRootsAfterTwentyMinutes(t *testing.T) {
	s, _, prepared, e, source := prepareCalculationFixture(t)
	first, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 1)
	if err != nil || first.Progress.AvailablePrices != 1 || first.Progress.PendingPrices != 1 {
		t.Fatal("first batch not retained", first, err)
	}
	now := prepared.CreatedAt.Add(20 * time.Minute)
	e.prices.now, s.calculations.now = func() time.Time { return now }, func() time.Time { return now }
	second, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 1)
	if err != nil || second.Status != "complete" || second.Progress.AvailablePrices != 2 || second.Progress.PendingPrices != 0 ||
		len(source.requests) != 2 || len(source.requests[1]) != 1 || second.Pools[0].APR == nil {
		t.Fatal("continuation lost previously priced root", second, err)
	}
	if second.Freshness.Status != "stale" || second.Freshness.SnapshotStatus != "stale" || second.Pools[0].CurrentFreshness.CurrentAPRAvailable ||
		second.BlockNumber != first.BlockNumber || second.BlockHash == nil || *second.BlockHash != *first.BlockHash ||
		!second.ExpiresAt.Equal(first.ExpiresAt) || second.ExpiresAt.Sub(second.CreatedAt) != time.Hour {
		t.Fatal("processing TTL was confused with current freshness", second.Freshness)
	}
	for _, d := range second.Pools[0].Diagnostics.Prices {
		if d.ValidityReference != "block_timestamp" || d.UpdatedAt.Unix() != int64(first.BlockTimestamp) ||
			!d.ValidUntil.Equal(time.Unix(int64(first.BlockTimestamp), 0).Add(15*time.Minute)) {
			t.Fatal("original block clock/expiry was rewritten", d)
		}
	}
}

func TestFixedBlockPricesRejectOtherBlocksAndAlteredObservationTimes(t *testing.T) {
	c := newBOLDConfirmationFixture()
	p := newStakeDAOCalculationPrices(c.end, c.stamp, false)
	key := prices.TokenKey{ChainID: 1, Address: boldUSDC}
	for _, q := range []prices.Quote{
		{USD: decimal.NewFromInt(1), UpdatedAt: time.Unix(int64(c.stamp), 0), BlockNumber: c.end + 1},
		{USD: decimal.NewFromInt(1), UpdatedAt: time.Unix(int64(c.stamp)+1, 0), BlockNumber: c.end},
	} {
		if err := p.Set(context.Background(), key, q); err == nil {
			t.Fatal("foreign snapshot admitted", q)
		}
	}
	err := p.EnsurePricesAt(context.Background(), 1, []common.Address{boldUSDC}, prices.Snapshot{Caller: c, Block: c.end + 1, Timestamp: c.stamp})
	if err == nil || len(c.priceBlocks) != 0 {
		t.Fatal("different block started RPC", err)
	}
}

func TestFixedLPTracksOriginalAPIObservationUntilExplicitRevaluation(t *testing.T) {
	c := newBOLDConfirmationFixture()
	p := newStakeDAOCalculationPrices(c.end, c.stamp, false)
	now := time.Unix(int64(c.stamp), 0)
	p.now = func() time.Time { return now }
	calls := boldAPITestSource(t, c, p, time.Minute, "")
	snapshot := prices.Snapshot{Caller: c, Block: c.end, Timestamp: c.stamp, Workers: 4}
	ctx := context.Background()
	if err := p.EnsurePricesAt(ctx, 1, []common.Address{boldYieldAsset, boldRouteToken}, snapshot); err != nil {
		t.Fatal(err)
	}
	lp, _ := p.GetTokenQuote(ctx, boldYieldAsset, 1)
	api, _ := p.GetTokenQuote(ctx, boldRouteToken, 1)
	now = now.Add(20 * time.Minute)
	if q, err := p.GetTokenQuote(ctx, boldYieldAsset, 1); err != nil || !sameFixedQuote(q, lp) || p.currentQuoteValid(ctx, prices.TokenKey{ChainID: 1, Address: boldYieldAsset}, q, now) {
		t.Fatal("fixed LP lost or incorrectly marked current after cache age", q, err)
	}
	if calls.Load() != 1 {
		t.Fatal("cache read refreshed API")
	}
	now = api.ValidUntil
	if _, err := p.GetTokenQuote(ctx, boldYieldAsset, 1); !errors.Is(err, prices.ErrPriceUnavailable) {
		t.Fatal("frozen block extended current API dependency", err)
	}
	if _, err := p.GetTokenQuote(ctx, boldUSDC, 1); err != nil {
		t.Fatal("pure onchain component disappeared", err)
	}
	tasks := []dto.StakeDAOCalculationTask{{Resolution: prices.Resolution{Token: boldYieldAsset, Status: "available"}, Attempts: 1}}
	invalidateCalculationQuotes(ctx, p, 1, tasks)
	if tasks[0].Status != "retryable" || tasks[0].Reason != "api_dependency_expired_or_changed" {
		t.Fatal("expired dependency did not get bounded refresh", tasks)
	}
	p.api = prices.NewLlamaSource(&http.Client{Transport: stakeDAOTestTransport(func(*http.Request) (*http.Response, error) {
		body, _ := json.Marshal(map[string]any{"coins": map[string]any{
			"ethereum:" + strings.ToLower(boldRouteToken.Hex()): map[string]any{"price": 1.02, "timestamp": now.Add(-time.Minute).Unix()},
		}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
	})})
	if err := p.EnsurePricesAt(ctx, 1, []common.Address{boldRouteToken}, snapshot); err != nil {
		t.Fatal(err)
	}
	newAPI, _ := p.GetTokenQuote(ctx, boldRouteToken, 1)
	if !newAPI.USD.Equal(api.USD) || !newAPI.UpdatedAt.After(api.UpdatedAt) {
		t.Fatal("new observation not preserved", newAPI)
	}
	// Identical USD does not revive an LP tied to the old, expired observation.
	if _, err := p.GetTokenQuote(ctx, boldYieldAsset, 1); err == nil {
		t.Fatal("API refresh silently relabeled old LP provenance")
	}
	if err := p.EnsurePricesAt(ctx, 1, []common.Address{boldYieldAsset}, snapshot); err != nil {
		t.Fatal(err)
	}
	revalued, err := p.GetTokenQuote(ctx, boldYieldAsset, 1)
	if err != nil || !revalued.USD.Equal(lp.USD) || !revalued.UpdatedAt.Equal(lp.UpdatedAt) || !revalued.ValidUntil.Equal(lp.ValidUntil) {
		t.Fatal("explicit revaluation changed block timestamps", revalued, err)
	}
	key := prices.TokenKey{ChainID: 1, Address: boldYieldAsset}
	record, _ := p.fixedRecord(key, revalued)
	if len(record.api) != 1 || !record.api[0].quote.UpdatedAt.Equal(newAPI.UpdatedAt) {
		t.Fatal("LP did not bind the new API observation", record)
	}
	tasks[0].Status, tasks[0].Attempts = "available", calculationMaxAttempts
	now = newAPI.ValidUntil
	invalidateCalculationQuotes(ctx, p, 1, tasks)
	if tasks[0].Status != "unavailable" {
		t.Fatal("expired dependency can loop forever", tasks)
	}
}

func TestFixedCurrentMetadataAndExpiredAPIDoNotMutateSnapshotValues(t *testing.T) {
	s, _, prepared, e, _ := prepareCalculationFixture(t)
	r, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 2)
	if err != nil || r.Freshness.Status != "fresh" || !r.Pools[0].CurrentFreshness.CurrentAPRAvailable {
		t.Fatal("fresh valuation not labeled current", r, err)
	}
	key := prices.TokenKey{ChainID: 1, Address: boldRouteToken}
	wall := time.Unix(int64(prepared.BlockTimestamp), 0)
	q := prices.Quote{USD: decimal.NewFromInt(1), Source: stakeDAOAPISource, UpdatedAt: wall.Add(-59 * time.Minute), ValidUntil: wall.Add(time.Minute)}
	_ = e.prices.PriceCache.Set(context.Background(), key, q)
	e.tasks = append(e.tasks, dto.StakeDAOCalculationTask{Resolution: prices.Resolution{Token: boldRouteToken, Status: "unavailable"}})
	e.prices.now = func() time.Time { return wall.Add(2 * time.Minute) }
	s.calculations.now = e.prices.now
	r, err = s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 2)
	if err != nil || r.Freshness.ExpiredAPIQuotes != 1 || r.Freshness.Status != "partial" || r.Pools[0].APR == nil {
		t.Fatal("API expiry confused with independently valid snapshot", r, err)
	}
	stored, _, _ := e.prices.PriceCache.Get(context.Background(), key)
	if !sameFixedQuote(stored, q) {
		t.Fatal("API deadline was extended")
	}
}

func TestFixedEMARoutesRetainBlockValidityWhileOrdinaryCacheExpires(t *testing.T) {
	p, f := newEMAFixture(t, true)
	p.fixed = &stakeDAOFixedPrices{block: f.snapshot.Block, timestamp: f.snapshot.Timestamp, records: make(map[prices.TokenKey]fixedPriceRecord)}
	p.now = time.Now
	token := stakeDAOEMARoutes[1].token
	if err := p.EnsurePricesAt(context.Background(), 1, []common.Address{token}, f.snapshot); err != nil {
		t.Fatal(err)
	}
	q, err := p.GetTokenQuote(context.Background(), token, 1)
	if err != nil || q.USD.String() != "0.792" || q.BlockNumber != f.snapshot.Block || p.currentQuoteValid(context.Background(), prices.TokenKey{ChainID: 1, Address: token}, q, time.Now()) {
		t.Fatal("old but valid block EMA lost or relabeled current", q, err)
	}
}

func TestFixedLPInvalidatesOnChangedAPIWhileOldObservationStillFresh(t *testing.T) {
	c := newBOLDConfirmationFixture()
	p := newStakeDAOCalculationPrices(c.end, c.stamp, false)
	p.now = func() time.Time { return time.Unix(int64(c.stamp), 0) }
	boldAPITestSource(t, c, p, time.Minute, "")
	ctx := context.Background()
	if err := p.EnsurePricesAt(ctx, 1, []common.Address{boldYieldAsset}, prices.Snapshot{Caller: c, Block: c.end, Timestamp: c.stamp}); err != nil {
		t.Fatal(err)
	}
	key := prices.TokenKey{ChainID: 1, Address: boldRouteToken}
	q, _ := p.GetTokenQuote(ctx, key.Address, 1)
	q.USD = decimal.RequireFromString("0.97")
	if err := p.PriceCache.Set(ctx, key, q); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GetTokenQuote(ctx, boldYieldAsset, 1); err == nil {
		t.Fatal("LP kept a value computed from a different API price")
	}
}

func TestFixedStrictCacheCannotImportMixedAPILP(t *testing.T) {
	c := newBOLDConfirmationFixture()
	p := newStakeDAOCalculationPrices(c.end, c.stamp, true)
	ctx := context.Background()
	api := prices.Quote{USD: decimal.NewFromInt(1), Source: stakeDAOAPISource, UpdatedAt: time.Unix(int64(c.stamp-60), 0), ValidUntil: time.Unix(int64(c.stamp+3540), 0)}
	_ = p.PriceCache.Set(ctx, prices.TokenKey{ChainID: 1, Address: boldRouteToken}, api)
	lp := prices.Quote{USD: decimal.NewFromInt(1), Source: "curve_stableswap_ng_nav", UpdatedAt: time.Unix(int64(c.stamp), 0), BlockNumber: c.end, Components: []common.Address{boldRouteToken}}
	key := prices.TokenKey{ChainID: 1, Address: boldYieldAsset}
	_ = p.PriceCache.Set(ctx, key, lp)
	if _, err := p.GetTokenQuote(ctx, key.Address, 1); err == nil {
		t.Fatal("untracked mixed API quote entered strict calculation")
	}
	if err := p.Set(ctx, key, lp); err == nil {
		t.Fatal("strict LP used a current API dependency")
	}
}
