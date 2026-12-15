package stakedao

import (
	"context"
	"errors"
	"testing"
	"time"

	"ABIevm/internal/service/prices"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

type slowPartialPrices struct {
	good      common.Address
	requested []common.Address
	ready     bool
}

func (p *slowPartialPrices) EnsurePrices(ctx context.Context, _ int64, tokens []common.Address) error {
	p.requested = append([]common.Address(nil), tokens...)
	p.ready = true
	<-ctx.Done()
	return ctx.Err()
}
func (p *slowPartialPrices) GetTokenPrice(ctx context.Context, token common.Address, _ int64) (decimal.Decimal, error) {
	if err := ctx.Err(); err != nil {
		return decimal.Zero, err
	}
	if p.ready && token == p.good {
		return decimal.NewFromInt(2), nil
	}
	return decimal.Zero, prices.ErrPriceUnavailable
}

func TestFullLoadKeepsPoolsAndValidPricesWhenPriceStageExpires(t *testing.T) {
	s, f := newPoolFixture(t)
	f.fullPrimary = true
	gauge := common.HexToAddress("0xaa")
	provider := &slowPartialPrices{good: f.assets[gauge]}
	s.prices = provider
	// Leave 60 seconds to the request but only ~100ms to price discovery.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute+100*time.Millisecond)
	defer cancel()
	start := time.Now()
	result, err := s.GetPools(ctx, "ethereum")
	if err != nil || result == nil || len(result.Pools) != 1 || ctx.Err() != nil || time.Since(start) > time.Second {
		t.Fatalf("price cutoff lost valid pool data: %v", err)
	}
	r := result.PriceResolution
	if r == nil || r.Status != "partial" || r.Reason != "price_resolution_budget_exceeded" || r.Available != 1 || r.Requested < 2 || result.Pools[0].TVL == nil || result.Pools[0].APR != nil {
		t.Fatalf("missing-price data fabricated or partial status hidden: %+v", result)
	}
	if result.Summary().PriceResolution != r {
		t.Fatal("compact response hid price coverage")
	}
	if !f.closed {
		t.Fatal("request RPC leaked")
	}
}

func TestPriceStageDoesNotHideCallerCancellation(t *testing.T) {
	s, _ := newPoolFixture(t)
	s.chainID = 1
	s.prices = &slowPartialPrices{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.resolvePoolPrices(ctx, 123, []common.Address{common.HexToAddress("0x11")}, 1, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("canceled parent presented as partial success", err)
	}
}

type observedCutoffPrices struct{ slowPartialPrices }

func (p *observedCutoffPrices) EnsurePricesAt(ctx context.Context, _ int64, tokens []common.Address, snapshot prices.Snapshot) error {
	snapshot.Observe(prices.Resolution{Token: tokens[0], BlockNumber: snapshot.Block, Route: prices.PriceRoute(tokens[0]), Status: "started"})
	<-ctx.Done()
	return ctx.Err()
}
func TestPriceReportSeparatesUnstartedAndInterruptedRoots(t *testing.T) {
	provider := &observedCutoffPrices{}
	service := &StakeDAOService{chainID: 1, prices: provider}
	first, second := common.HexToAddress("0x11"), common.HexToAddress("0x22")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute+30*time.Millisecond)
	defer cancel()
	report, err := service.resolvePoolPrices(ctx, 123, []common.Address{first, second}, 1, true)
	if err != nil || report == nil || len(report.Tokens) != 2 {
		t.Fatalf("missing report: %+v %v", report, err)
	}
	a, b := report.Tokens[0], report.Tokens[1]
	if a.Token != first || a.Status != "interrupted" || a.Reason != "deadline_exceeded" || b.Token != second || b.Status != "not_started" || b.Reason != "budget_exceeded_before_start" {
		t.Fatalf("budget hid execution evidence: %+v", report.Tokens)
	}
}

type expiredObservedPrice struct{ slowPartialPrices }

func (p *expiredObservedPrice) EnsurePricesAt(_ context.Context, _ int64, tokens []common.Address, snapshot prices.Snapshot) error {
	snapshot.Observe(prices.Resolution{Token: tokens[0], BlockNumber: snapshot.Block, Status: "available"})
	return nil
}
func TestPriceReportDoesNotAdvertiseExpiredCompletedQuote(t *testing.T) {
	service := &StakeDAOService{chainID: 1, prices: &expiredObservedPrice{}}
	report, err := service.resolvePoolPrices(context.Background(), 123, []common.Address{common.HexToAddress("0x11")}, 1, true)
	if err != nil || report.Available != 0 || len(report.Tokens) != 1 || report.Tokens[0].Status != "unavailable" || report.Tokens[0].Reason != "quote_expired_or_missing" {
		t.Fatalf("expired quote advertised as available: %+v %v", report, err)
	}
}
