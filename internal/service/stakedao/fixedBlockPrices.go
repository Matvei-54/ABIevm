package stakedao

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"ABIevm/internal/service/prices"
	"github.com/ethereum/go-ethereum/common"
)

// Exists only inside one manual calculation. API observations keep wall-clock
// validity; all contract observations must match this exact block and time.
type stakeDAOFixedPrices struct {
	block     uint64
	timestamp uint64
	mu        sync.RWMutex
	records   map[prices.TokenKey]fixedPriceRecord
}

type fixedAPIReference struct {
	key   prices.TokenKey
	quote prices.Quote
}

type fixedPriceRecord struct {
	quote prices.Quote
	api   []fixedAPIReference
}

func newStakeDAOCalculationPrices(block, timestamp uint64, strict bool) *stakeDAOPrices {
	p := newStakeDAOPrices(nil)
	p.fixed = &stakeDAOFixedPrices{block: block, timestamp: timestamp, records: make(map[prices.TokenKey]fixedPriceRecord)}
	p.strict, p.allowCurrentAPI = strict, !strict
	if strict {
		p.api = nil
	}
	return p
}

func sameFixedQuote(a, b prices.Quote) bool {
	return a.USD.Equal(b.USD) && a.Source == b.Source && a.SourceContract == b.SourceContract &&
		a.BlockNumber == b.BlockNumber && a.UpdatedAt.Equal(b.UpdatedAt) && a.ValidUntil.Equal(b.ValidUntil) &&
		slices.Equal(a.Components, b.Components)
}

func copyFixedQuote(q prices.Quote) prices.Quote {
	q.Components = append([]common.Address(nil), q.Components...)
	return q
}

func (p *stakeDAOPrices) onchainTime() time.Time {
	if p.fixed != nil {
		return time.Unix(int64(p.fixed.timestamp), 0)
	}
	return p.now()
}

func (p *stakeDAOPrices) validQuoteAtReference(key prices.TokenKey, q prices.Quote) bool {
	api := stakeDAOAPIQuote(key, q)
	if p.strict && api {
		return false
	}
	if p.fixed != nil {
		if api {
			return q.BlockNumber == 0 && validStakeDAOQuoteFor(key, q, p.now())
		}
		if key.ChainID != 1 || q.BlockNumber != p.fixed.block || !q.UpdatedAt.Equal(p.onchainTime()) {
			return false
		}
		return validStakeDAOQuoteFor(key, q, p.onchainTime())
	}
	return validStakeDAOQuoteFor(key, q, p.now())
}

// These routes read their anchors directly from contracts, without HTTP/store
// dependencies. Their Components are provenance, not missing API records.
func fixedDirectOnchain(key prices.TokenKey, q prices.Quote) bool {
	return len(q.Components) == 0 || q.Source == stakeDAOEMASource && stakeDAOIsEMAToken(key.Address) ||
		q.Source == boldConfirmedSource && key.Address == boldRouteToken
}

func (p *stakeDAOPrices) fixedRecord(key prices.TokenKey, q prices.Quote) (fixedPriceRecord, bool) {
	p.fixed.mu.RLock()
	r, found := p.fixed.records[key]
	p.fixed.mu.RUnlock()
	return r, found && sameFixedQuote(r.quote, q)
}

func (p *stakeDAOPrices) validFixedAPIReferences(ctx context.Context, refs []fixedAPIReference, now time.Time) bool {
	for _, ref := range refs {
		if !validStakeDAOQuoteFor(ref.key, ref.quote, now) {
			return false
		}
		current, found, err := p.PriceCache.Get(ctx, ref.key)
		if err != nil || !found || !sameFixedQuote(current, ref.quote) {
			return false
		}
	}
	return true
}

func (p *stakeDAOPrices) validFixedCachedQuote(ctx context.Context, key prices.TokenKey, q prices.Quote) bool {
	if !p.validQuoteAtReference(key, q) {
		return false
	}
	if stakeDAOAPIQuote(key, q) {
		return true
	}
	r, found := p.fixedRecord(key, q)
	if !found {
		return fixedDirectOnchain(key, q)
	}
	return p.validFixedAPIReferences(ctx, r.api, p.now())
}

func (p *stakeDAOPrices) fixedAPIDependencies(ctx context.Context, key prices.TokenKey, q prices.Quote) ([]fixedAPIReference, error) {
	if fixedDirectOnchain(key, q) {
		return nil, nil
	}
	refs := make(map[prices.TokenKey]prices.Quote)
	add := func(ref fixedAPIReference) error {
		if old, found := refs[ref.key]; found && !sameFixedQuote(old, ref.quote) {
			return errors.New("inconsistent API observations in fixed LP valuation")
		}
		refs[ref.key] = copyFixedQuote(ref.quote)
		return nil
	}
	for _, component := range q.Components {
		childKey := prices.TokenKey{ChainID: key.ChainID, Address: component}
		child, found, err := p.PriceCache.Get(ctx, childKey)
		if err != nil || !found || !p.validFixedCachedQuote(ctx, childKey, child) {
			return nil, prices.ErrPriceUnavailable
		}
		if stakeDAOAPIQuote(childKey, child) {
			if err := add(fixedAPIReference{childKey, child}); err != nil {
				return nil, err
			}
		} else if record, ok := p.fixedRecord(childKey, child); ok {
			for _, ref := range record.api {
				if err := add(ref); err != nil {
					return nil, err
				}
			}
		}
	}
	out := make([]fixedAPIReference, 0, len(refs))
	for key, quote := range refs {
		out = append(out, fixedAPIReference{key, quote})
	}
	return out, nil
}

func (p *stakeDAOPrices) setFixedQuote(ctx context.Context, key prices.TokenKey, q prices.Quote) error {
	refs, err := p.fixedAPIDependencies(ctx, key, q)
	if err != nil {
		return err
	}
	p.fixed.mu.Lock()
	defer p.fixed.mu.Unlock()
	if err := p.PriceCache.Set(ctx, key, q); err != nil {
		return err
	}
	p.fixed.records[key] = fixedPriceRecord{quote: copyFixedQuote(q), api: refs}
	return nil
}

// Bypass the shared service's wall-clock cache admission only for the private
// fixed-block calculation. The contract resolver itself validates every feed,
// EMA, LP and dependency at Snapshot.Timestamp. No shared price file changes.
func (p *stakeDAOPrices) ensureFixedPrices(ctx context.Context, chainID int64, tokens []common.Address, snapshot prices.Snapshot) error {
	if chainID != 1 || snapshot.Block != p.fixed.block || snapshot.Timestamp != p.fixed.timestamp {
		return errors.New("price snapshot differs from prepared calculation")
	}
	source := p.fixedSource
	if source == nil {
		source = p.source
	}
	quotes, fetchErr := source.FetchAt(ctx, chainID, tokens, snapshot)
	storeCtx := ctx
	cancel := func() {}
	if ctx.Err() != nil && len(quotes) > 0 {
		storeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	}
	defer cancel()
	store := stakeDAOEngineQuotes{p}
	for _, token := range tokens {
		if q, found := quotes[token]; found {
			// The production resolver already persisted the exact provenance.
			// Test/custom sources may only return a map, so admit those here too.
			key := prices.TokenKey{ChainID: chainID, Address: token}
			if old, ok, _ := p.cached(storeCtx, key); ok && (sameFixedQuote(old, q) ||
				stakeDAOAPIQuote(key, old) && stakeDAOAPIQuote(key, q) && old.USD.Equal(q.USD) && old.ValidUntil.Equal(q.ValidUntil)) {
				continue
			}
			if err := store.Set(storeCtx, prices.TokenKey{ChainID: chainID, Address: token}, q); err != nil {
				return errors.Join(fetchErr, err)
			}
		}
	}
	return fetchErr
}

func (p *stakeDAOPrices) calculationQuoteFailure(ctx context.Context, key prices.TokenKey) (string, bool) {
	q, found, _ := p.PriceCache.Get(ctx, key)
	if found && stakeDAOAPIQuote(key, q) {
		return "api_quote_expired_or_invalid", true
	}
	if found && p.fixed != nil {
		if record, ok := p.fixedRecord(key, q); ok && len(record.api) > 0 {
			return "api_dependency_expired_or_changed", true
		}
	}
	return "snapshot_quote_unavailable", false
}
