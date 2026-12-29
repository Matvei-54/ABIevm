package stakedao

import (
	"context"
	"sync"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

type stakeDAOPriceEvidenceKey struct{}
type stakeDAOAPICycleKey struct{}
type stakeDAOAPIFetchKey struct{}
type stakeDAOAPICycle struct {
	once       sync.Once
	ctx        context.Context
	chainID    int64
	snapshot   prices.Snapshot
	emaMu      sync.Mutex
	emaResults map[common.Address]*stakeDAOEMAResult
	boldOnce   sync.Once
	boldQuote  prices.Quote
	boldErr    error
}

// PriceCache stores Quote, not the timestamp-free floats used by legacy Curve.
// Cache reads never issue HTTP. Only an EnsurePricesAt cycle may fetch misses.
type stakeDAOPrices struct {
	base        prices.Provider
	PriceCache  *prices.MemoryStore
	api         prices.Source
	contracts   *prices.TokenPriceService
	source      stakeDAOContractPriceSource
	ema         *stakeDAOEMAStore
	boldAPI     stakeDAOBOLDAPIRecord
	fixed       *stakeDAOFixedPrices
	fixedSource prices.SnapshotSource
	strict      bool
	// Only the opt-in manual current-price mode may accept an API observation
	// later than the preparation block. Its original timestamp stays public.
	allowCurrentAPI bool
	now             func() time.Time
}

func newStakeDAOPrices(base prices.Provider) *stakeDAOPrices {
	p := &stakeDAOPrices{base: base, PriceCache: prices.NewMemoryStore(), api: prices.NewLlamaSource(nil), now: time.Now, ema: newStakeDAOEMAStore()}
	engineQuotes := stakeDAOEngineQuotes{prices: p}
	p.source = stakeDAOContractPriceSource{prices.NewContractSource(engineQuotes)}
	p.contracts = prices.NewTokenPriceService(engineQuotes, p.source)
	return p
}
func (p *stakeDAOPrices) cached(ctx context.Context, key prices.TokenKey) (prices.Quote, bool, error) {
	if err := ctx.Err(); err != nil {
		return prices.Quote{}, false, err
	}
	if key.ChainID == 1 && stakeDAOIsEMAToken(key.Address) {
		return p.cachedEMA(ctx, key)
	}
	if provider, ok := p.base.(quoteProvider); ok {
		q, err := provider.GetTokenQuote(ctx, key.Address, key.ChainID)
		if err == nil && p.validCachedQuote(ctx, key, q) {
			return q, true, nil
		}
	}
	q, found, err := p.PriceCache.Get(ctx, key)
	if err != nil {
		return q, false, err
	}
	return q, found && p.validCachedQuote(ctx, key, q), nil
}
func (p *stakeDAOPrices) validCachedQuote(ctx context.Context, key prices.TokenKey, q prices.Quote) bool {
	if p.fixed != nil {
		return p.validFixedCachedQuote(ctx, key, q)
	}
	return p.validQuoteAtReference(key, q)
}
func (p *stakeDAOPrices) Get(ctx context.Context, key prices.TokenKey) (prices.Quote, bool, error) {
	if key.ChainID == 1 && stakeDAOIsEMAToken(key.Address) {
		return p.emaPrice(ctx, key)
	}
	q, found, err := p.cached(ctx, key)
	if err != nil || found {
		return q, found, err
	}
	if key.ChainID == 1 && key.Address == boldRouteToken {
		return p.boldCurrentPrice(ctx, key)
	}
	approved := false
	for _, token := range stakeDAOAPIBaseTokens {
		if key.Address == token {
			approved = true
			break
		}
	}
	if cycle, ok := ctx.Value(stakeDAOAPICycleKey{}).(*stakeDAOAPICycle); ok && approved && p.api != nil && key.ChainID == 1 && ctx.Value(stakeDAOAPIFetchKey{}) == true {
		cycle.once.Do(func() { p.fetchBasePrices(cycle.ctx, cycle.chainID) })
		return p.cached(ctx, key)
	}
	return q, false, nil
}
func (p *stakeDAOPrices) Set(ctx context.Context, key prices.TokenKey, q prices.Quote) error {
	if !p.validQuoteAtReference(key, q) {
		return prices.ErrPriceUnavailable
	}
	if p.fixed != nil {
		return p.setFixedQuote(ctx, key, q)
	}
	return p.PriceCache.Set(ctx, key, q)
}
func (p *stakeDAOPrices) GetTokenQuote(ctx context.Context, token common.Address, chainID int64) (prices.Quote, error) {
	q, found, err := p.cached(ctx, prices.TokenKey{ChainID: chainID, Address: token})
	if err != nil {
		return prices.Quote{}, err
	}
	if !found {
		return prices.Quote{}, prices.ErrPriceUnavailable
	}
	return q, nil
}
func (p *stakeDAOPrices) GetTokenPrice(ctx context.Context, token common.Address, chainID int64) (decimal.Decimal, error) {
	q, err := p.GetTokenQuote(ctx, token, chainID)
	return q.USD, err
}
func (p *stakeDAOPrices) EnsurePrices(ctx context.Context, chainID int64, tokens []common.Address) error {
	if p.base == nil {
		return prices.ErrPriceUnavailable
	}
	return p.base.EnsurePrices(ctx, chainID, tokens)
}
func (p *stakeDAOPrices) EnsurePricesAt(ctx context.Context, chainID int64, tokens []common.Address, snapshot prices.Snapshot) error {
	snapshot = p.boldAPISnapshotEvidence(ctx, snapshot)
	cycle := &stakeDAOAPICycle{ctx: ctx, chainID: chainID, snapshot: snapshot}
	ctx = context.WithValue(ctx, stakeDAOAPICycleKey{}, cycle)
	if p.fixed != nil {
		return p.ensureFixedPrices(ctx, chainID, tokens, snapshot)
	}
	if p.strict {
		_, err := p.source.FetchAt(ctx, chainID, tokens, snapshot)
		return err
	}
	return p.contracts.EnsurePricesAt(ctx, chainID, tokens, snapshot)
}
func (p *stakeDAOPrices) fetchBasePrices(ctx context.Context, chainID int64) {
	var missing []common.Address
	for _, token := range stakeDAOAPIBaseTokens {
		if _, found, err := p.cached(ctx, prices.TokenKey{ChainID: chainID, Address: token}); err == nil && !found {
			missing = append(missing, token)
		}
	}
	if len(missing) == 0 {
		return
	}
	quotes, fetchErr := p.api.Fetch(ctx, chainID, missing)
	for _, token := range missing {
		check := dto.APIPriceCheck{Token: token, Source: "defillama_current", Status: "unavailable", Reason: "api_quote_missing"}
		q, found := quotes[token]
		if found {
			updated := q.UpdatedAt
			check.UpdatedAt = &updated
			validUntil := updated.Add(stakeDAOAPIMaxAge)
			check.ValidUntil = &validUntil
			value := q.USD.String()
			check.USD = &value
			q.Source = stakeDAOAPISource
			q.ValidUntil = q.UpdatedAt.Add(stakeDAOAPIMaxAge)
			if validStakeDAOQuoteFor(prices.TokenKey{ChainID: chainID, Address: token}, q, p.now()) {
				q.SourceContract = common.Address{}
				q.BlockNumber = 0
				q.Components = nil
				if err := p.PriceCache.Set(ctx, prices.TokenKey{ChainID: chainID, Address: token}, q); err == nil {
					check.Status, check.Reason = "available", ""
				}
			} else {
				check.Reason = "api_quote_invalid_stale_or_future"
			}
		} else if fetchErr != nil {
			check.Reason = "api_unavailable"
		}
		annotateAPIFreshness(&check, p.now())
		if sink, ok := ctx.Value(stakeDAOPriceEvidenceKey{}).(func(dto.APIPriceCheck)); ok {
			sink(check)
		}
	}
	// An API miss does not become zero or a hard RPC failure. The existing
	// contract resolver may still find a reviewed onchain route for this token.
}

// Enable HTTP dependencies only while resolving a snapshot, not during cache reads.
type stakeDAOContractPriceSource struct{ *prices.ContractSource }

func (s stakeDAOContractPriceSource) FetchAt(ctx context.Context, chainID int64, tokens []common.Address, snapshot prices.Snapshot) (map[common.Address]prices.Quote, error) {
	return s.ContractSource.FetchAt(context.WithValue(ctx, stakeDAOAPIFetchKey{}, true), chainID, tokens, snapshot)
}

func (p *stakeDAOPrices) cachedAPIPrices(ctx context.Context, chainID int64) []dto.APIPriceCheck {
	var checks []dto.APIPriceCheck
	for _, token := range append(append([]common.Address(nil), stakeDAOAPIBaseTokens...), boldRouteToken) {
		q, err := p.GetTokenQuote(ctx, token, chainID)
		if err == nil && q.Source == "defillama_current" {
			usd, updated, validUntil := q.USD.String(), q.UpdatedAt, q.ValidUntil
			check := dto.APIPriceCheck{Token: token, Source: q.Source, Status: "cache_hit", USD: &usd, UpdatedAt: &updated, ValidUntil: &validUntil}
			if token == boldRouteToken {
				check.FetchedAt = p.boldAPIFetchedAt(q)
				check.OnchainReason = p.boldAPIOnchainReason(q)
			}
			annotateAPIFreshness(&check, p.now())
			checks = append(checks, check)
		}
	}
	return checks
}
