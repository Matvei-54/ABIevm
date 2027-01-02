package stakedao

import (
	"context"
	"errors"
	"sync"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
)

const stakeDAOAPITimeout = 5 * time.Second

type stakeDAOOnchainOnlyKey struct{}
type stakeDAOCurrentPriceResult struct {
	done  chan struct{}
	quote prices.Quote
	err   error
}
type stakeDAOAPIRecord struct {
	quote prices.Quote
	check dto.APIPriceCheck
}
type stakeDAOAPIRecords struct {
	mu      sync.RWMutex
	records map[common.Address]stakeDAOAPIRecord
}
type stakeDAOAPIProvider struct {
	name   string
	source prices.Source
}
type stakeDAOAPIChain struct{ providers []stakeDAOAPIProvider }
type stakeDAOAPIPolicy struct {
	now           func() time.Time
	snapshot      prices.Snapshot
	allowCurrent  bool
	onchainReason string
}

func newStakeDAOAPIChain() *stakeDAOAPIChain {
	return &stakeDAOAPIChain{providers: []stakeDAOAPIProvider{
		{stakeDAOAPISource, prices.NewLlamaSource(nil)},
		{stakeDAOCoinGeckoSource, newStakeDAOCoinGecko(nil)},
	}}
}

func (s *stakeDAOAPIChain) Fetch(ctx context.Context, chainID int64, tokens []common.Address) (map[common.Address]prices.Quote, error) {
	q, _, err := s.fetchChecked(ctx, chainID, tokens, stakeDAOAPIPolicy{now: time.Now, allowCurrent: true})
	return q, err
}

// Each provider receives only unresolved exact addresses. A stale/invalid
// observation is evidence, never a successful price or a new cache clock.
func (s *stakeDAOAPIChain) fetchChecked(ctx context.Context, chainID int64, tokens []common.Address, policy stakeDAOAPIPolicy) (map[common.Address]prices.Quote, []dto.APIPriceCheck, error) {
	result := make(map[common.Address]prices.Quote)
	var checks []dto.APIPriceCheck
	var lastErr error
	for _, provider := range s.providers {
		if err := ctx.Err(); err != nil {
			return result, checks, err
		}
		var missing []common.Address
		seen := make(map[common.Address]bool)
		for _, token := range tokens {
			if _, ok := result[token]; !ok && !seen[token] && chainID == 1 && stakeDAOAPIAddress(token) {
				missing = append(missing, token)
				seen[token] = true
			}
		}
		if len(missing) == 0 {
			break
		}
		fetchCtx, cancel := context.WithTimeout(ctx, stakeDAOAPITimeout)
		quotes, err := provider.source.Fetch(fetchCtx, chainID, missing)
		cancel()
		lastErr = err
		for _, token := range missing {
			q, found := quotes[token]
			q, check := stakeDAOCheckAPIQuote(chainID, token, provider.name, q, found, err, policy)
			checks = append(checks, check)
			if check.Status == "available" {
				result[token] = q
			}
		}
	}
	if len(result) == len(tokens) {
		lastErr = nil
	}
	return result, checks, lastErr
}

func stakeDAOCheckAPIQuote(chainID int64, token common.Address, source string, q prices.Quote, found bool, fetchErr error, policy stakeDAOAPIPolicy) (prices.Quote, dto.APIPriceCheck) {
	fetchedAt := policy.now().UTC()
	check := dto.APIPriceCheck{Token: token, Source: source, Status: "unavailable", Reason: "api_quote_missing", OnchainReason: policy.onchainReason, FetchedAt: &fetchedAt}
	if found {
		updated, usd := q.UpdatedAt, q.USD.String()
		deadline := updated.Add(stakeDAOAPIMaxAge)
		if !q.ValidUntil.IsZero() && q.ValidUntil.Before(deadline) {
			deadline = q.ValidUntil
		}
		q.Source, q.ValidUntil = source, deadline
		q.SourceContract, q.BlockNumber, q.Components = common.Address{}, 0, nil
		check.UpdatedAt, check.ValidUntil, check.USD = &updated, &deadline, &usd
		switch {
		case !validStakeDAOQuoteFor(prices.TokenKey{ChainID: chainID, Address: token}, q, policy.now()) || !stakeDAOAPIQuote(prices.TokenKey{ChainID: chainID, Address: token}, q):
			check.Reason = "api_quote_invalid_stale_or_future"
		case !policy.allowCurrent && policy.snapshot.Timestamp != 0 && updated.After(time.Unix(int64(policy.snapshot.Timestamp), 0).Add(time.Minute)):
			check.Reason = "api_quote_after_snapshot"
		default:
			check.Status, check.Reason = "available", ""
		}
	} else if fetchErr != nil {
		check.Reason = "api_unavailable"
		var httpErr stakeDAOAPIHTTPError
		if errors.As(fetchErr, &httpErr) && httpErr.status == 429 {
			check.Reason = "api_rate_limited"
		}
	}
	annotateAPIFreshness(&check, policy.now())
	return q, check
}

func (p *stakeDAOPrices) fetchAPIPrices(ctx context.Context, chainID int64, tokens []common.Address, policy stakeDAOAPIPolicy) (map[common.Address]prices.Quote, error) {
	result := make(map[common.Address]prices.Quote)
	if p.strict || p.api == nil || chainID != 1 {
		return result, prices.ErrPriceUnavailable
	}
	var checks []dto.APIPriceCheck
	var err error
	if chain, ok := p.api.(*stakeDAOAPIChain); ok {
		result, checks, err = chain.fetchChecked(ctx, chainID, tokens, policy)
	} else {
		fetchCtx, cancel := context.WithTimeout(ctx, stakeDAOAPITimeout)
		quotes, fetchErr := p.api.Fetch(fetchCtx, chainID, tokens)
		cancel()
		err = fetchErr
		for _, token := range tokens {
			q, found := quotes[token]
			q, check := stakeDAOCheckAPIQuote(chainID, token, stakeDAOAPISource, q, found, fetchErr, policy)
			checks = append(checks, check)
			if check.Status == "available" {
				result[token] = q
			}
		}
	}
	for i := range checks {
		check := &checks[i]
		if check.Status == "available" {
			q := result[check.Token]
			if ctx.Err() != nil || p.PriceCache.Set(ctx, prices.TokenKey{ChainID: chainID, Address: check.Token}, q) != nil {
				check.Status, check.Reason = "unavailable", "api_quote_cache_write_canceled"
				delete(result, check.Token)
			} else {
				p.apiRecords.mu.Lock()
				if p.apiRecords.records == nil {
					p.apiRecords.records = make(map[common.Address]stakeDAOAPIRecord)
				}
				p.apiRecords.records[check.Token] = stakeDAOAPIRecord{q, *check}
				p.apiRecords.mu.Unlock()
			}
		}
		if sink, ok := ctx.Value(stakeDAOPriceEvidenceKey{}).(func(dto.APIPriceCheck)); ok {
			sink(*check)
		}
	}
	return result, err
}

func (p *stakeDAOPrices) apiCheck(token common.Address, q prices.Quote) dto.APIPriceCheck {
	p.apiRecords.mu.RLock()
	record, found := p.apiRecords.records[token]
	p.apiRecords.mu.RUnlock()
	if !found || !sameFixedQuote(record.quote, q) {
		return dto.APIPriceCheck{}
	}
	return record.check
}

// One result per token and snapshot cycle, shared by roots and LP dependencies.
// Inner onchain resolution disables all HTTP hooks, preventing recursive waits
// between tokens while retaining the reviewed local EMA routes.
func (p *stakeDAOPrices) currentPrice(ctx context.Context, key prices.TokenKey, cycle *stakeDAOAPICycle) (prices.Quote, bool, error) {
	cycle.priceMu.Lock()
	if cycle.priceResults == nil {
		cycle.priceResults = make(map[common.Address]*stakeDAOCurrentPriceResult)
	}
	entry, found := cycle.priceResults[key.Address]
	if !found {
		entry = &stakeDAOCurrentPriceResult{done: make(chan struct{})}
		cycle.priceResults[key.Address] = entry
	}
	cycle.priceMu.Unlock()
	if !found {
		entry.quote, entry.err = p.readCurrentPrice(ctx, key, cycle)
		close(entry.done)
	}
	select {
	case <-entry.done:
		return entry.quote, entry.err == nil, entry.err
	case <-ctx.Done():
		return prices.Quote{}, false, ctx.Err()
	}
}

func (p *stakeDAOPrices) readCurrentPrice(ctx context.Context, key prices.TokenKey, cycle *stakeDAOAPICycle) (prices.Quote, error) {
	onchainCtx := context.WithValue(ctx, stakeDAOOnchainOnlyKey{}, true)
	onchainReason := "onchain_price_unavailable"
	var q prices.Quote
	var err error
	if stakeDAOIsEMAToken(key.Address) {
		q, _, err = p.emaPrice(onchainCtx, key)
		cycle.emaMu.Lock()
		diagnostic := cycle.emaResults[key.Address]
		cycle.emaMu.Unlock()
		if diagnostic != nil && diagnostic.diagnostic.Reason != "" {
			onchainReason = diagnostic.diagnostic.Reason
		}
	} else {
		snapshot := cycle.snapshot
		snapshot.Workers = 1
		snapshot.Observe = func(r prices.Resolution) {
			if r.Token == key.Address && r.Reason != "" {
				onchainReason = r.Reason
			}
		}
		quotes, fetchErr := p.source.ContractSource.FetchAt(onchainCtx, key.ChainID, []common.Address{key.Address}, snapshot)
		q, err = quotes[key.Address], fetchErr
	}
	if err == nil && q.USD.IsPositive() {
		return q, nil
	}
	if err == nil {
		err = prices.ErrPriceUnavailable
	}
	if ctx.Err() != nil {
		return prices.Quote{}, ctx.Err()
	}
	snapshot := cycle.snapshot
	if p.strict || p.api == nil || snapshot.Block == 0 || snapshot.Timestamp == 0 || snapshot.Caller == nil || snapshot.Timestamp > uint64(p.now().Add(time.Minute).Unix()) {
		return prices.Quote{}, err
	}
	quotes, _ := p.fetchAPIPrices(ctx, key.ChainID, []common.Address{key.Address}, stakeDAOAPIPolicy{p.now, snapshot, p.allowCurrentAPI, onchainReason})
	if q, found := quotes[key.Address]; found {
		return q, nil
	}
	if ctx.Err() != nil {
		return prices.Quote{}, ctx.Err()
	}
	return prices.Quote{}, err
}
