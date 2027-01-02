package stakedao

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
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
	return s.resolvePoolPricesWithBudget(ctx, block, tokens, workers, bounded, 2*time.Minute, time.Minute)
}

func (s *StakeDAOService) resolvePoolPricesWithBudget(ctx context.Context, block uint64, tokens []common.Address, workers int, bounded bool, maximum, reserve time.Duration) (*dto.StakeDAOPriceResolution, error) {
	if s.prices == nil {
		return nil, nil
	}
	priceCtx := ctx
	cancel := func() {}
	report := &dto.StakeDAOPriceResolution{Status: "available"}
	if bounded {
		var budget time.Duration
		priceCtx, cancel, budget = loadStageContext(ctx, maximum, reserve)
		report.BudgetSeconds = budget.Seconds()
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
	// Keep evidence local to this invocation, including roots never scheduled.
	uniqueTokens := make([]common.Address, 0, len(tokens))
	observations := make(map[common.Address]prices.Resolution)
	for _, token := range tokens {
		if token == (common.Address{}) {
			continue
		}
		if _, ok := observations[token]; !ok {
			uniqueTokens = append(uniqueTokens, token)
			observations[token] = prices.Resolution{Token: token, BlockNumber: block, Route: prices.PriceRoute(token), Status: "not_started"}
		}
	}
	tokens = uniqueTokens
	report.Requested = len(tokens)
	var observationMu sync.Mutex
	emaEvidence := make(map[common.Address]dto.EMARouteDiagnostic)
	priceCtx = context.WithValue(priceCtx, stakeDAOEMAEvidenceKey{}, func(check dto.EMARouteDiagnostic) {
		observationMu.Lock()
		defer observationMu.Unlock()
		emaEvidence[check.Token] = check
	})
	priceCtx = context.WithValue(priceCtx, stakeDAOPriceEvidenceKey{}, func(check dto.APIPriceCheck) {
		observationMu.Lock()
		defer observationMu.Unlock()
		report.APIPrices = append(report.APIPrices, check)
	})
	observe := func(info prices.Resolution) {
		observationMu.Lock()
		defer observationMu.Unlock()
		observations[info.Token] = info
		// Keep the BOLD route visible even if a fatal transport error later
		// makes the HTTP handler return its standard 502 response.
		if info.Token == common.HexToAddress("0xefc6516323fbd28e80b85a497b65a86243a54b3e") && info.Status != "started" {
			if p := progressFrom(ctx); p != nil {
				p.logger.Info("StakeDAO BOLD LP price route", "event", "price_route_done", "stage", "prices", "token", info.Token.Hex(), "block", info.BlockNumber, "route", info.Route, "status", info.Status, "reason", info.Reason, "contract", info.Contract.Hex(), "method", info.Method, "http_status", info.HTTPStatus, "rpc_code", info.RPCCode, "elapsed_ms", info.ElapsedMilliseconds)
			}
		}
	}
	defer cancel()
	if report != nil && len(tokens) == 0 {
		return report, nil
	}
	started := time.Now()
	var priceErr error
	if provider, ok := s.prices.(prices.SnapshotProvider); ok {
		priceErr = provider.EnsurePricesAt(priceCtx, s.chainID, tokens, prices.Snapshot{Caller: s.client, Block: block, Timestamp: s.snapshotTime, Workers: workers, Observe: observe})
	} else {
		priceErr = s.prices.EnsurePrices(priceCtx, s.chainID, tokens)
	}
	if ctx.Err() != nil {
		return report, ctx.Err()
	}
	limited := bounded && errors.Is(priceCtx.Err(), context.DeadlineExceeded)
	var httpErr rpc.HTTPError
	var rpcFailure error
	if (!limited || errors.As(priceErr, &httpErr)) && errors.Is(priceErr, prices.ErrPriceRPCUnavailable) {
		// Preserve per-token evidence for the manual continuation endpoint.
		// Ordinary callers still receive the same fatal RPC error.
		rpcFailure = fmt.Errorf("%w: token prices: %w", ErrRPCUnavailable, priceErr)
	}
	if report != nil {
		for _, route := range stakeDAOEMARoutes {
			if check, ok := emaEvidence[route.token]; ok {
				if provider, ok := s.prices.(*stakeDAOPrices); ok && check.ValidUntil != nil && !provider.onchainTime().Before(*check.ValidUntil) && check.Status == "available" {
					check.Status, check.Reason, check.USD = "unavailable", "ema_quote_expired_during_resolution", nil
				}
				report.EMARoutes = append(report.EMARoutes, check)
				if info, exists := observations[check.Token]; exists {
					// An EMA rejection remains visible above, while a successful
					// API fallback is the actual root route used for valuation.
					if provider, ok := s.prices.(*stakeDAOPrices); ok {
						if q, err := provider.GetTokenQuote(ctx, check.Token, s.chainID); err == nil && stakeDAOAPIQuote(prices.TokenKey{ChainID: s.chainID, Address: check.Token}, q) {
							info.Route, info.Status, info.Reason = q.Source, "available", ""
							info.Contract, info.Method, info.HTTPStatus, info.RPCCode = common.Address{}, "", 0, 0
							observations[check.Token] = info
							continue
						}
					}
					info.Route = stakeDAOEMASource
					if check.Status != "available" {
						info.Status, info.Reason = check.Status, check.Reason
						info.Contract, info.Method, info.HTTPStatus, info.RPCCode = check.FailedContract, check.FailedMethod, check.HTTPStatus, check.RPCCode
					}
					observations[check.Token] = info
				}
			}
		}
		report.ElapsedMilliseconds = time.Since(started).Milliseconds()
		if provider, ok := s.prices.(*stakeDAOPrices); ok {
			for i := range report.APIPrices {
				check := &report.APIPrices[i]
				annotateAPIFreshness(check, provider.now())
				if (check.Status == "available" || check.Status == "cache_hit") && (check.FreshnessStatus == "expired" || check.FreshnessStatus == "invalid") {
					check.Status, check.Reason = "unavailable", "api_quote_expired_during_resolution"
				}
			}
			seen := make(map[common.Address]bool)
			for _, check := range report.APIPrices {
				seen[check.Token] = true
			}
			for _, check := range provider.cachedAPIPrices(ctx, s.chainID) {
				if !seen[check.Token] {
					report.APIPrices = append(report.APIPrices, check)
				}
			}
		}
		for _, token := range tokens {
			if _, err := s.prices.GetTokenPrice(ctx, token, s.chainID); err == nil {
				report.Available++
				info := observations[token]
				if info.Status != "available" && info.Status != "cache_hit" {
					info.Status, info.Reason = "available", ""
				}
				observations[token] = info
			} else {
				info := observations[token]
				if info.Status == "available" || info.Status == "cache_hit" {
					info.Status, info.Reason = "unavailable", "quote_expired_or_missing"
					observations[token] = info
				}
			}
		}
		for _, token := range tokens {
			info := observations[token]
			if limited {
				switch info.Status {
				case "not_started":
					info.Reason = "budget_exceeded_before_start"
				case "started":
					info.Status, info.Reason = "interrupted", "deadline_exceeded"
				}
			} else if info.Status == "not_started" {
				info.Status, info.Reason = "unavailable", "provider_diagnostics_unavailable"
			}
			report.Tokens = append(report.Tokens, info)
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
	return report, rpcFailure
}
