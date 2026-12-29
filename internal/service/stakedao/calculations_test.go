package stakedao

import (
	"context"
	"errors"
	"math"
	"math/big"
	"reflect"
	"testing"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/shopspring/decimal"
)

type calculationTestSource struct {
	block    uint64
	requests [][]common.Address
	failures map[common.Address]int
	quotes   map[common.Address]int64
	onFetch  func()
}

func (s *calculationTestSource) Fetch(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
	panic("manual calculation lost its snapshot")
}
func (s *calculationTestSource) FetchAt(_ context.Context, _ int64, tokens []common.Address, snapshot prices.Snapshot) (map[common.Address]prices.Quote, error) {
	if snapshot.Block != s.block {
		panic("mixed snapshot blocks")
	}
	s.requests = append(s.requests, append([]common.Address(nil), tokens...))
	quotes := make(map[common.Address]prices.Quote)
	var failure error
	for _, token := range tokens {
		snapshot.Observe(prices.Resolution{Token: token, BlockNumber: snapshot.Block, Status: "started"})
		if s.failures[token] > 0 {
			s.failures[token]--
			snapshot.Observe(prices.Resolution{Token: token, BlockNumber: snapshot.Block, Status: "failed", Reason: "rpc_http_error", HTTPStatus: 429})
			failure = errors.Join(failure, prices.ErrPriceRPCUnavailable, rpc.HTTPError{StatusCode: 429})
			continue
		}
		usd, ok := s.quotes[token]
		if !ok {
			snapshot.Observe(prices.Resolution{Token: token, BlockNumber: snapshot.Block, Status: "failed", Reason: "unsupported_or_invalid_data"})
			continue
		}
		quotes[token] = prices.Quote{USD: decimal.NewFromInt(usd), UpdatedAt: time.Unix(int64(snapshot.Timestamp), 0), Source: "fixture", BlockNumber: snapshot.Block, ValidUntil: time.Unix(int64(snapshot.Timestamp), 0).Add(15 * time.Minute)}
		snapshot.Observe(prices.Resolution{Token: token, BlockNumber: snapshot.Block, Status: "available"})
	}
	if s.onFetch != nil {
		s.onFetch()
	}
	return quotes, failure
}

func prepareCalculationFixture(t *testing.T) (*StakeDAOService, *fixtureRPC, *dto.StakeDAOCalculationResponse, *calculation, *calculationTestSource) {
	t.Helper()
	s, f := newPoolFixture(t)
	f.fullPrimary, f.headerTime = true, uint64(time.Now().Truncate(time.Second).Unix())
	r, err := s.PrepareCalculation(context.Background(), "ethereum", CalculationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.calculations.get("ethereum", r.CalculationID)
	if err != nil {
		t.Fatal(err)
	}
	source := &calculationTestSource{block: r.BlockNumber, quotes: map[common.Address]int64{f.assets[common.HexToAddress("0xaa")]: 2, f.rewardToken: 3}, failures: make(map[common.Address]int)}
	e.prices.fixedSource = source
	return s, f, r, e, source
}

func TestCalculationPrepareDoesNotFetchPricesOrValuePools(t *testing.T) {
	s, f := newPoolFixture(t)
	f.fullPrimary, f.headerTime = true, uint64(time.Now().Unix())
	spy := &slowPartialPrices{}
	s.prices = spy
	r, err := s.PrepareCalculation(context.Background(), "ethereum", CalculationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "ready_for_prices" || r.Storage != "memory" || r.PriceResolution != nil || len(spy.requested) != 0 || f.codeReads != 0 || len(r.Pools) != 1 || r.Pools[0].TVL != nil || r.Pools[0].APR != nil || r.Pools[0].APRStatus != "not_calculated" {
		t.Fatalf("preparation performed pricing: %+v", r)
	}
	if r.BlockHash == nil || r.BlockTimestamp != f.headerTime || r.PoolReads == nil || r.Progress.PendingPrices != 2 || r.ExpiresAt.Sub(r.CreatedAt) != calculationTTL {
		t.Fatalf("missing resumable snapshot: %+v", r)
	}
	for _, block := range f.callBlocks {
		if block != r.BlockNumber {
			t.Fatal("metadata mixed blocks")
		}
	}
	if !f.closed {
		t.Fatal("preparation leaked its RPC client")
	}
}

func TestCalculationSequentialStepsReuseReadsAndMatchExistingAPR(t *testing.T) {
	s, f, prepared, entry, source := prepareCalculationFixture(t)
	metadataCalls := len(f.callBlocks)
	queries := len(f.queries)
	// Mutating the public result must not alter the private snapshot.
	wrong := "999999"
	prepared.Pools[0].AssetAmount = &wrong
	first, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if first.Progress.AvailablePrices != 1 || first.Progress.PendingPrices != 1 || first.Status != "partial" || first.Pools[0].APR != nil {
		t.Fatalf("first chunk claimed a completed APR: %+v", first)
	}
	// Node head advancing between requests must not change the prepared block.
	f.latest += 100
	second, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if second.Status != "complete" || second.Progress.AvailablePrices != 2 || second.Pools[0].APR == nil || second.Pools[0].APRStatus != "available" || second.Pools[0].TVL == nil {
		t.Fatalf("continuation failed: %+v", second)
	}
	if second.BlockNumber != source.block || *second.Pools[0].AssetAmount == wrong || len(f.callBlocks) != metadataCalls || len(f.queries) != queries {
		t.Fatal("second phase repeated metadata or changed snapshot")
	}
	if len(source.requests) != 2 || len(source.requests[0]) != 1 || len(source.requests[1]) != 1 || source.requests[0][0] == source.requests[1][0] {
		t.Fatal("continuation repeated a completed price", source.requests)
	}
	if !entry.raw.Pools[0].RewardsComplete || !entry.raw.Pools[0].VaultExtrasComplete {
		t.Fatal("internal completeness lost during cloning")
	}
	worker := &StakeDAOService{chainID: 1, prices: s.prices}
	baseline, _ := boundedCalculationClone(entry.raw)
	worker.valuePool(context.Background(), &baseline.Pools[0])
	worker.valueRewards(context.Background(), &baseline.Pools[0])
	if baseline.Pools[0].APR == nil || math.Abs(*baseline.Pools[0].APR-*second.Pools[0].APR) > 1e-10 || *baseline.Pools[0].TVL != *second.Pools[0].TVL {
		t.Fatal("split calculation changed the yield formula")
	}
	// Idempotent completed call does not refresh root prices.
	third, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 1)
	if err != nil || third.Status != "complete" || len(source.requests) != 2 {
		t.Fatal("completed step repeated work", err)
	}
}

func TestCalculationRetriesTemporaryFailuresAndFinishesUnsupportedRoots(t *testing.T) {
	s, f, prepared, entry, source := prepareCalculationFixture(t)
	asset := f.assets[common.HexToAddress("0xaa")]
	source.failures[asset] = 1
	first, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 2)
	if err != nil || first.Progress.RetryablePrices != 1 || first.Progress.AvailablePrices != 1 {
		t.Fatalf("RPC failure discarded good data: %+v %v", first, err)
	}
	second, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 2)
	if err != nil || second.Status != "complete" || second.Pools[0].APR == nil || len(source.requests[1]) != 1 || source.requests[1][0] != asset {
		t.Fatalf("retry failed: %+v %v", second, err)
	}
	// Permanent unsupported data is terminal, never converted to zero/$1.
	entry.tasks[0].Status = "pending"
	missing := entry.tasks[0].Token
	entry.prices = newStakeDAOCalculationPrices(prepared.BlockNumber, prepared.BlockTimestamp, false)
	delete(source.quotes, missing)
	entry.prices.fixedSource = source
	third, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 1)
	if err != nil || third.Progress.UnavailablePrices < 1 {
		t.Fatal("unsupported root not recorded", err)
	}
	for _, task := range third.PriceTasks {
		if task.Token == missing && (task.Status != "unavailable" || task.Reason != "unsupported_or_invalid_data") {
			t.Fatalf("unsupported route fabricated: %+v", task)
		}
	}
}

func TestCalculationRetryLimit(t *testing.T) {
	s, _, prepared, _, source := prepareCalculationFixture(t)
	for token := range source.quotes {
		source.failures[token] = 10
	}
	for range calculationMaxAttempts {
		if _, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 2); err != nil {
			t.Fatal(err)
		}
	}
	r, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 2)
	if err != nil || r.Status != "complete_with_unavailable_prices" || r.Progress.UnavailablePrices != 2 || len(source.requests) != calculationMaxAttempts {
		t.Fatalf("unbounded retry loop: %+v %v", r, err)
	}
}

type calculationBudgetSource struct{ first common.Address }

func (s calculationBudgetSource) Fetch(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
	panic("missing snapshot")
}
func (s calculationBudgetSource) FetchAt(ctx context.Context, _ int64, tokens []common.Address, snapshot prices.Snapshot) (map[common.Address]prices.Quote, error) {
	result := make(map[common.Address]prices.Quote)
	for i, token := range tokens {
		snapshot.Observe(prices.Resolution{Token: token, BlockNumber: snapshot.Block, Status: "started"})
		if i == 0 {
			result[token] = prices.Quote{USD: decimal.NewFromInt(2), UpdatedAt: time.Unix(int64(snapshot.Timestamp), 0), BlockNumber: snapshot.Block, Source: "fixture"}
			snapshot.Observe(prices.Resolution{Token: token, BlockNumber: snapshot.Block, Status: "available"})
		} else {
			<-ctx.Done()
			return result, ctx.Err()
		}
	}
	return result, nil
}

func TestCalculationBudgetPreservesCompletedPricesForNextRequest(t *testing.T) {
	s, _, prepared, e, source := prepareCalculationFixture(t)
	e.prices.fixedSource = calculationBudgetSource{}
	// The resolver reserves 20 seconds for valuation/history/header checks,
	// leaving a real short price cutoff without canceling the parent request.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second+50*time.Millisecond)
	defer cancel()
	first, err := s.CalculatePreparedPools(ctx, "ethereum", prepared.CalculationID, 2)
	if err != nil || ctx.Err() != nil || first.Progress.AvailablePrices != 1 || first.Progress.RetryablePrices != 1 {
		t.Fatalf("budget discarded partial work: %+v %v", first, err)
	}
	e.prices.fixedSource = source
	second, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 2)
	if err != nil || second.Status != "complete" || len(source.requests) != 1 || len(source.requests[0]) != 1 {
		t.Fatalf("continuation did not retain completed quote: %+v %v", second, err)
	}
}

func TestCalculationFinalHeaderCheckRejectsOrphanedValuation(t *testing.T) {
	s, f, prepared, e, source := prepareCalculationFixture(t)
	before := append([]dto.StakeDAOCalculationTask(nil), e.tasks...)
	source.onFetch = func() { f.reorg = true }
	r, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 2)
	if r != nil || !errors.Is(err, ErrCalculationSnapshot) || !reflect.DeepEqual(before, e.tasks) {
		t.Fatal("orphaned values were committed/returned", err)
	}
	if _, err := s.calculations.get("ethereum", prepared.CalculationID); !errors.Is(err, ErrCalculationMissing) {
		t.Fatal("orphaned provider cache can be reused")
	}
}

func TestCalculationBlockQuotesSurviveWallClockExpiryWithoutRelabeling(t *testing.T) {
	s, _, prepared, e, source := prepareCalculationFixture(t)
	if _, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 2); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(int64(prepared.BlockTimestamp), 0).Add(35 * time.Minute)
	e.prices.now = func() time.Time { return now }
	s.calculations.now = func() time.Time { return now }
	r, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 2)
	if err != nil || r.Pools[0].TVL == nil || r.Pools[0].APR == nil || r.Progress.AvailablePrices != 2 || len(source.requests) != 1 {
		t.Fatalf("fixed block quote was lost: %+v %v", r, err)
	}
	if r.Freshness.Status != "stale" || r.Pools[0].CurrentFreshness.CurrentAPRAvailable || r.Pools[0].CurrentFreshness.CurrentTVLAvailable {
		t.Fatal("old block presented as current", r.Freshness, r.Pools[0].CurrentFreshness)
	}
	for _, q := range r.Pools[0].Diagnostics.Prices {
		if q.Source != stakeDAOAPISource && q.UpdatedAt.Unix() != int64(prepared.BlockTimestamp) {
			t.Fatal("source time relabeled", q)
		}
	}
}

func TestCalculationExpiryConcurrencyAndReorg(t *testing.T) {
	s, f, prepared, entry, source := prepareCalculationFixture(t)
	entry.mu.Lock()
	_, err := s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 1)
	entry.mu.Unlock()
	if !errors.Is(err, ErrCalculationBusy) {
		t.Fatal("concurrent step not rejected", err)
	}
	if _, err := s.calculations.get("base", prepared.CalculationID); !errors.Is(err, ErrCalculationMissing) {
		t.Fatal("cross-network identifier accepted")
	}
	f.reorg = true
	_, err = s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 1)
	if !errors.Is(err, ErrCalculationSnapshot) || len(source.requests) != 0 {
		t.Fatal("reorg did not stop calculation before pricing", err)
	}
	if _, err := s.calculations.get("ethereum", prepared.CalculationID); !errors.Is(err, ErrCalculationMissing) {
		t.Fatal("orphaned snapshot remained usable")
	}
	f.reorg = false
	prepared, err = s.PrepareCalculation(context.Background(), "ethereum", CalculationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.calculations.now = func() time.Time { return prepared.ExpiresAt }
	_, err = s.CalculatePreparedPools(context.Background(), "ethereum", prepared.CalculationID, 1)
	if !errors.Is(err, ErrCalculationMissing) {
		t.Fatal("expired snapshot remained usable", err)
	}
}

func TestCalculationStrictModeIsolationAndExplicitBlock(t *testing.T) {
	s, f := newPoolFixture(t)
	f.headerTime = uint64(time.Now().Unix())
	gauge := common.HexToAddress("0xaa")
	for _, options := range []CalculationOptions{{StrictPrices: true}, {Gauges: []common.Address{gauge}, BlockNumber: 4400}} {
		r, err := s.PrepareCalculation(context.Background(), "ethereum", options)
		if err != nil {
			t.Fatal(err)
		}
		e, _ := s.calculations.get("ethereum", r.CalculationID)
		if !r.StrictPrices || !e.prices.strict || e.prices.api != nil || e.prices.base != nil {
			t.Fatal("strict manual mode can access API/shared prices")
		}
		if options.BlockNumber != 0 && r.BlockNumber != options.BlockNumber {
			t.Fatal("explicit prepare block ignored")
		}
		if _, err := e.prices.GetTokenQuote(context.Background(), f.assets[gauge], 1); !errors.Is(err, prices.ErrPriceUnavailable) {
			t.Fatal("shared current quote leaked into strict calculation")
		}
	}
}

func TestCalculationCurrentAPIKeepsOriginalTimestamp(t *testing.T) {
	s, _, _, entry, _ := prepareCalculationFixture(t)
	now := time.Now().Truncate(time.Second)
	quote := prices.Quote{USD: decimal.RequireFromString("0.98"), Source: stakeDAOAPISource,
		UpdatedAt: now, ValidUntil: now.Add(stakeDAOAPIMaxAge)}
	key := prices.TokenKey{ChainID: 1, Address: stakeDAOAPIBaseTokens[0]}
	if err := entry.prices.PriceCache.Set(context.Background(), key, quote); err != nil {
		t.Fatal(err)
	}
	snapshot := prices.Snapshot{Block: entry.raw.BlockNumber, Timestamp: uint64(now.Add(-5 * time.Minute).Unix())}
	ctx := context.WithValue(context.Background(), stakeDAOAPICycleKey{}, &stakeDAOAPICycle{snapshot: snapshot})
	engine := stakeDAOEngineQuotes{entry.prices}
	q, found, err := engine.Get(ctx, key)
	if err != nil || !found || !q.UpdatedAt.Equal(time.Unix(int64(snapshot.Timestamp), 0)) {
		t.Fatal("manual current quote cannot be used after metadata read", err)
	}
	public, err := entry.prices.GetTokenQuote(ctx, key.Address, key.ChainID)
	if err != nil || !public.UpdatedAt.Equal(now) || !public.ValidUntil.Equal(quote.ValidUntil) || public.BlockNumber != 0 {
		t.Fatal("API timestamp/deadline was fabricated", public, err)
	}
	// The ordinary service's block guard is unchanged.
	ordinary := s.prices.(*stakeDAOPrices)
	_ = ordinary.PriceCache.Set(context.Background(), key, quote)
	if _, found, _ := (stakeDAOEngineQuotes{ordinary}).Get(ctx, key); found {
		t.Fatal("manual API policy leaked into ordinary pricing")
	}
}

func TestCalculationCancellationDoesNotAdvanceQueue(t *testing.T) {
	s, _, prepared, e, _ := prepareCalculationFixture(t)
	before := append([]dto.StakeDAOCalculationTask(nil), e.tasks...)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.CalculatePreparedPools(ctx, "ethereum", prepared.CalculationID, 1)
	if err == nil || !reflect.DeepEqual(before, e.tasks) {
		t.Fatal("canceled request advanced queue")
	}
}

func TestCalculationCacheHasFixedTTLAndCapacity(t *testing.T) {
	c := newCalculationCache()
	now := c.now()
	for range calculationCapacity {
		if _, err := c.put(&calculation{network: "ethereum", expires: now.Add(calculationTTL)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.put(&calculation{}); !errors.Is(err, ErrCalculationCapacity) {
		t.Fatal("cache grew beyond capacity")
	}
	c.now = func() time.Time { return now.Add(calculationTTL) }
	if _, err := c.put(&calculation{expires: now.Add(2 * calculationTTL)}); err != nil || len(c.entries) != 1 {
		t.Fatal("expired entries not reclaimed", err)
	}
}

type calculationSlowRPC struct{ stakeDAORPC }

func (calculationSlowRPC) ChainID(ctx context.Context) (*big.Int, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCalculationRPCTimeoutIsLocal(t *testing.T) {
	c := &calculationRPC{stakeDAORPC: calculationSlowRPC{}, timeout: 10 * time.Millisecond}
	ctx := context.Background()
	_, err := c.ChainID(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatal("RPC timeout canceled its parent or was ignored", err)
	}
}
