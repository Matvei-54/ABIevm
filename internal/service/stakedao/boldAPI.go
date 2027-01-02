package stakedao

import (
	"ABIevm/internal/service/prices"
	"context"
	"time"
)

// Compatibility name for the existing BOLD diagnostics/tests. All approved
// tokens now use the same bounded provider chain and provenance store.
const boldAPITimeout = stakeDAOAPITimeout

func (p *stakeDAOPrices) boldAPISnapshotEvidence(ctx context.Context, snapshot prices.Snapshot) prices.Snapshot {
	observe := snapshot.Observe
	if observe != nil {
		snapshot.Observe = func(r prices.Resolution) {
			if r.Status == "available" || r.Status == "cache_hit" {
				key := prices.TokenKey{ChainID: 1, Address: r.Token}
				q, found, _ := p.cached(ctx, key)
				if found && stakeDAOAPIQuote(key, q) {
					r.Route = q.Source
				}
			}
			observe(r)
		}
	}
	return snapshot
}

func (p *stakeDAOPrices) boldAPIFetchedAt(q prices.Quote) *time.Time {
	check := p.apiCheck(boldRouteToken, q)
	if check.FetchedAt == nil {
		return nil
	}
	t := *check.FetchedAt
	return &t
}
