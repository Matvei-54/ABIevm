package stakedao

import (
	"context"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/shopspring/decimal"
)

const calculationCurrentMaxAge = 15 * time.Minute

func currentQuoteDeadline(key prices.TokenKey, q prices.Quote) time.Time {
	age := stakeDAOPriceMaxAge
	if stakeDAOAPIQuote(key, q) {
		age = stakeDAOAPIMaxAge
	}
	d := q.UpdatedAt.Add(age)
	if !q.ValidUntil.IsZero() && q.ValidUntil.Before(d) {
		d = q.ValidUntil
	}
	return d
}

func (p *stakeDAOPrices) currentQuoteValid(ctx context.Context, key prices.TokenKey, q prices.Quote, now time.Time) bool {
	if !validStakeDAOQuoteFor(key, q, now) {
		return false
	}
	if p.fixed != nil && !stakeDAOAPIQuote(key, q) {
		if record, found := p.fixedRecord(key, q); found {
			return p.validFixedAPIReferences(ctx, record.api, now)
		}
		return fixedDirectOnchain(key, q)
	}
	return true
}

func diagnosticQuote(d dto.PriceDiagnostic) prices.Quote {
	usd, _ := decimal.NewFromString(d.USD)
	return prices.Quote{USD: usd, UpdatedAt: d.UpdatedAt, ValidUntil: d.ValidUntil, Source: d.Source,
		SourceContract: d.SourceContract, BlockNumber: d.BlockNumber, Components: d.Components}
}

func (e *calculation) addCalculationFreshness(r *dto.StakeDAOCalculationResponse, now time.Time) {
	ctx := context.Background() // Local memory reads only; no network or new work.
	snapshot := time.Unix(int64(r.BlockTimestamp), 0)
	age := now.Sub(snapshot)
	f := dto.CalculationFreshness{EvaluatedAt: now.UTC(), SnapshotBlockNumber: r.BlockNumber,
		SnapshotTimestamp: snapshot.UTC(), SnapshotAgeSeconds: max(0, int64(age/time.Second)),
		SnapshotStatus: "fresh", MaxSnapshotAgeSeconds: int64(calculationCurrentMaxAge / time.Second)}
	if age < -time.Minute || r.BlockTimestamp == 0 {
		f.SnapshotStatus = "invalid"
	} else if age >= calculationCurrentMaxAge {
		f.SnapshotStatus = "stale"
	}
	r.ValuationScope = "fixed_block"
	expiredAPI := make(map[prices.TokenKey]bool)
	addAPI := func(key prices.TokenKey, q prices.Quote) {
		r.ValuationScope = "fixed_block_with_current_api"
		if !validStakeDAOQuoteFor(key, q, now) {
			expiredAPI[key] = true
		}
	}
	for _, task := range e.tasks {
		key := prices.TokenKey{ChainID: 1, Address: task.Token}
		q, found, _ := e.prices.PriceCache.Get(ctx, key)
		if !found {
			continue
		}
		if stakeDAOAPIQuote(key, q) {
			addAPI(key, q)
		} else if e.prices.fixed != nil {
			if record, ok := e.prices.fixedRecord(key, q); ok {
				for _, ref := range record.api {
					addAPI(ref.key, ref.quote)
				}
			}
		}
	}
	f.ExpiredAPIQuotes = len(expiredAPI)
	for i := range r.Pools {
		pool := &r.Pools[i]
		current := &dto.CalculationPoolFreshness{Status: "not_calculated"}
		pool.CurrentFreshness = current
		if r.Stage == "prepared" {
			continue
		}
		deadline := snapshot.Add(calculationCurrentMaxAge)
		current.ValidUntil = &deadline
		pricesCurrent, assetCurrent := true, true
		if pool.Diagnostics != nil {
			for _, d := range pool.Diagnostics.Prices {
				key, q := prices.TokenKey{ChainID: 1, Address: d.Token}, diagnosticQuote(d)
				if qd := currentQuoteDeadline(key, q); qd.Before(deadline) {
					deadline = qd
				}
				if !e.prices.currentQuoteValid(ctx, key, q, now) {
					pricesCurrent = false
					if d.Token == pool.AssetAddress {
						assetCurrent = false
					}
				}
			}
		}
		if f.SnapshotStatus != "fresh" {
			current.Status, current.Reasons = "stale", []string{"snapshot_not_current"}
		} else if !pricesCurrent {
			current.Status, current.Reasons = "stale", []string{"quote_not_current"}
		} else {
			current.Status = "fresh"
		}
		current.CurrentTVLAvailable = f.SnapshotStatus == "fresh" && assetCurrent && pool.TVL != nil
		current.CurrentAPRAvailable = current.Status == "fresh" && pool.APR != nil && pool.APRStatus == "available"
		if pool.TVL == nil && pool.APR == nil {
			current.Status = "unavailable"
			current.Reasons = append(current.Reasons, pool.APRReasons...)
			for _, token := range calculationPoolTokens(*pool) {
				if reason, refreshable := e.prices.calculationQuoteFailure(ctx, prices.TokenKey{ChainID: 1, Address: token}); refreshable {
					current.Reasons = append(current.Reasons, reason)
				}
			}
		}
		switch current.Status {
		case "fresh":
			f.FreshPools++
		case "stale":
			f.StalePools++
		default:
			f.UnavailablePools++
		}
	}
	f.Status = f.SnapshotStatus
	if r.Stage == "prepared" {
		f.Status = "not_calculated"
	} else if f.Status == "fresh" && (f.StalePools > 0 || f.ExpiredAPIQuotes > 0) {
		f.Status = "partial"
	}
	r.Freshness = f
}
