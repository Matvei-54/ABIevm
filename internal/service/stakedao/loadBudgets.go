package stakedao

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
)

// Price discovery cannot consume the deadline needed to value already loaded
// pools, read bounded yield history and verify the calculation block.
func loadStageContext(ctx context.Context, maximum, reserve time.Duration) (context.Context, context.CancelFunc, time.Duration) {
	budget := maximum
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, max(time.Duration(0), time.Until(deadline)-reserve))
	}
	child, cancel := context.WithTimeout(ctx, budget)
	return child, cancel, budget
}

func (s *StakeDAOService) resolvePoolPrices(ctx context.Context, block uint64, tokens []common.Address, workers int, bounded bool) (*dto.StakeDAOPriceResolution, error) {
	if s.prices == nil {
		return nil, nil
	}
	priceCtx := ctx
	cancel := func() {}
	var report *dto.StakeDAOPriceResolution
	if bounded {
		var budget time.Duration
		priceCtx, cancel, budget = loadStageContext(ctx, 2*time.Minute, time.Minute)
		report = &dto.StakeDAOPriceResolution{Status: "available", BudgetSeconds: budget.Seconds()}
		// Common reward/dependency tokens first. A bounded cold pass then helps
		// the largest number of pools; pool response order is unaffected.
		counts := make(map[common.Address]int)
		for _, token := range tokens {
			if token != (common.Address{}) {
				counts[token]++
			}
		}
		unique := make([]common.Address, 0, len(counts))
		seen := make(map[common.Address]bool)
		for _, token := range tokens {
			if token != (common.Address{}) && !seen[token] {
				seen[token] = true
				unique = append(unique, token)
			}
		}
		sort.SliceStable(unique, func(i, j int) bool { return counts[unique[i]] > counts[unique[j]] })
		tokens = unique
		report.Requested = len(tokens)
	}
	defer cancel()
	if report != nil && len(tokens) == 0 {
		return report, nil
	}
	started := time.Now()
	var priceErr error
	if provider, ok := s.prices.(prices.SnapshotProvider); ok {
		priceErr = provider.EnsurePricesAt(priceCtx, s.chainID, tokens, prices.Snapshot{Caller: s.client, Block: block, Timestamp: s.snapshotTime, Workers: workers})
	} else {
		priceErr = s.prices.EnsurePrices(priceCtx, s.chainID, tokens)
	}
	if ctx.Err() != nil {
		return report, ctx.Err()
	}
	limited := bounded && errors.Is(priceCtx.Err(), context.DeadlineExceeded)
	var httpErr rpc.HTTPError
	if (!limited || errors.As(priceErr, &httpErr)) && errors.Is(priceErr, prices.ErrPriceRPCUnavailable) {
		return report, fmt.Errorf("%w: token prices: %w", ErrRPCUnavailable, priceErr)
	}
	if report != nil {
		report.ElapsedMilliseconds = time.Since(started).Milliseconds()
		for _, token := range tokens {
			if _, err := s.prices.GetTokenPrice(ctx, token, s.chainID); err == nil {
				report.Available++
			}
		}
		if report.Available < report.Requested || limited {
			report.Status, report.Reason = "partial", "price_unavailable"
			if limited {
				report.Reason = "price_resolution_budget_exceeded"
			}
		}
		if p := progressFrom(ctx); p != nil {
			p.logger.Info("StakeDAO price resolution", "event", "price_resolution_done", "stage", "prices", "status", report.Status, "reason", report.Reason, "tokens_requested", report.Requested, "tokens_available", report.Available, "budget_seconds", report.BudgetSeconds, "elapsed_ms", report.ElapsedMilliseconds)
		}
	}
	return report, nil
}
