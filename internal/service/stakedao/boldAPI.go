package stakedao

import (
	"context"
	"sync"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
)

const boldAPITimeout = 5 * time.Second

type stakeDAOBOLDOnchainKey struct{}

// Quote does not carry an HTTP receipt time. Keep that metadata locally,
// associated with the exact source observation, without changing shared prices.
type stakeDAOBOLDAPIRecord struct {
	mu    sync.RWMutex
	quote prices.Quote
	check dto.APIPriceCheck
}

func (p *stakeDAOPrices) boldAPISnapshotEvidence(ctx context.Context, snapshot prices.Snapshot) prices.Snapshot {
	observe := snapshot.Observe
	if observe != nil {
		snapshot.Observe = func(r prices.Resolution) {
			if r.Token == boldRouteToken && (r.Status == "available" || r.Status == "cache_hit") {
				q, found, _ := p.cached(ctx, prices.TokenKey{ChainID: 1, Address: boldRouteToken})
				if found && q.Source == stakeDAOAPISource {
					r.Route = stakeDAOAPISource
				}
			}
			observe(r)
		}
	}
	return snapshot
}

func (p *stakeDAOPrices) boldAPICheck(q prices.Quote) dto.APIPriceCheck {
	p.boldAPI.mu.RLock()
	defer p.boldAPI.mu.RUnlock()
	old := p.boldAPI.quote
	if q.Source != stakeDAOAPISource || old.Source != q.Source || !old.USD.Equal(q.USD) ||
		!old.UpdatedAt.Equal(q.UpdatedAt) || !old.ValidUntil.Equal(q.ValidUntil) {
		return dto.APIPriceCheck{}
	}
	return p.boldAPI.check
}

func (p *stakeDAOPrices) boldAPIFetchedAt(q prices.Quote) *time.Time {
	check := p.boldAPICheck(q)
	if check.FetchedAt == nil {
		return nil
	}
	t := *check.FetchedAt
	return &t
}

func (p *stakeDAOPrices) boldAPIOnchainReason(q prices.Quote) string {
	return p.boldAPICheck(q).OnchainReason
}

// Called only for a cache miss during a current Ethereum snapshot resolution.
// Both direct BOLD roots and LP dependencies share one onchain/HTTP attempt per
// cycle. The inner resolver bypasses this hook, so it cannot recurse into itself.
func (p *stakeDAOPrices) boldCurrentPrice(ctx context.Context, key prices.TokenKey) (prices.Quote, bool, error) {
	cycle, ok := ctx.Value(stakeDAOAPICycleKey{}).(*stakeDAOAPICycle)
	if !ok || p.strict || p.api == nil || key.ChainID != 1 || key.Address != boldRouteToken ||
		ctx.Value(stakeDAOAPIFetchKey{}) != true || ctx.Value(stakeDAOBOLDOnchainKey{}) == true {
		return prices.Quote{}, false, nil
	}
	cycle.boldOnce.Do(func() {
		cycle.boldQuote, cycle.boldErr = p.readBOLDCurrentPrice(ctx, cycle)
	})
	if err := ctx.Err(); err != nil {
		return prices.Quote{}, false, err
	}
	return cycle.boldQuote, cycle.boldErr == nil, cycle.boldErr
}

func (p *stakeDAOPrices) readBOLDCurrentPrice(ctx context.Context, cycle *stakeDAOAPICycle) (prices.Quote, error) {
	key := prices.TokenKey{ChainID: 1, Address: boldRouteToken}
	snapshot := cycle.snapshot
	// Retain the rejected onchain reason without overwriting the outer root's
	// resolution evidence (which may be an LP rather than BOLD itself).
	onchainReason := "onchain_price_unavailable"
	snapshot.Workers = 1
	snapshot.Observe = func(r prices.Resolution) {
		if r.Token == boldRouteToken && r.Reason != "" {
			onchainReason = r.Reason
		}
	}
	onchainCtx := context.WithValue(ctx, stakeDAOBOLDOnchainKey{}, true)
	quotes, onchainErr := p.source.ContractSource.FetchAt(onchainCtx, 1, []common.Address{boldRouteToken}, snapshot)
	if q, found := quotes[boldRouteToken]; found && onchainErr == nil {
		return q, nil
	}
	if onchainErr == nil {
		onchainErr = prices.ErrPriceUnavailable
	}
	if err := ctx.Err(); err != nil {
		return prices.Quote{}, err
	}
	// Invalid snapshots must never trigger a current-price HTTP request.
	if snapshot.Block == 0 || snapshot.Timestamp == 0 || snapshot.Caller == nil ||
		snapshot.Timestamp > uint64(time.Now().Add(time.Minute).Unix()) {
		return prices.Quote{}, onchainErr
	}
	apiCtx, cancel := context.WithTimeout(ctx, boldAPITimeout)
	quotes, fetchErr := p.api.Fetch(apiCtx, 1, []common.Address{boldRouteToken})
	cancel()
	fetchedAt := p.now().UTC()
	check := dto.APIPriceCheck{Token: boldRouteToken, Source: stakeDAOAPISource,
		Status: "unavailable", Reason: "api_quote_missing", OnchainReason: onchainReason}
	q, found := quotes[boldRouteToken]
	if found {
		updated, usd := q.UpdatedAt, q.USD.String()
		deadline := updated.Add(stakeDAOAPIMaxAge)
		if !q.ValidUntil.IsZero() && q.ValidUntil.Before(deadline) {
			deadline = q.ValidUntil
		}
		q.Source, q.ValidUntil = stakeDAOAPISource, deadline
		q.SourceContract, q.BlockNumber, q.Components = common.Address{}, 0, nil
		check.UpdatedAt, check.FetchedAt, check.ValidUntil, check.USD = &updated, &fetchedAt, &deadline, &usd
		switch {
		case !validStakeDAOQuoteFor(key, q, p.now()):
			check.Reason = "api_quote_invalid_stale_or_future"
		case !p.allowCurrentAPI && updated.After(time.Unix(int64(snapshot.Timestamp), 0).Add(time.Minute)):
			check.Reason = "api_quote_after_snapshot"
		case ctx.Err() != nil:
			check.Reason = "api_quote_cache_write_canceled"
		default:
			// These checks also reject zero/negative prices and zero/future
			// timestamps. The existing LlamaSource maps only exact chain/address
			// response keys to the explicitly requested token.
			if err := p.PriceCache.Set(ctx, key, q); err == nil {
				check.Status, check.Reason = "available", ""
				p.boldAPI.mu.Lock()
				p.boldAPI.quote, p.boldAPI.check = q, check
				p.boldAPI.mu.Unlock()
			} else {
				check.Reason = "api_quote_cache_write_canceled"
			}
		}
	} else if fetchErr != nil {
		check.Reason = "api_unavailable"
	}
	annotateAPIFreshness(&check, p.now())
	if sink, ok := ctx.Value(stakeDAOPriceEvidenceKey{}).(func(dto.APIPriceCheck)); ok {
		sink(check)
	}
	if check.Status == "available" {
		return q, nil
	}
	// A failed API fallback does not fabricate $1 or hide the onchain failure.
	// Existing strict/confirmation behavior can still explain that failure.
	return prices.Quote{}, onchainErr
}
