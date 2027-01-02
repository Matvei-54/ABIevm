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
	ctx          context.Context
	chainID      int64
	snapshot     prices.Snapshot
	emaMu        sync.Mutex
	emaResults   map[common.Address]*stakeDAOEMAResult
	priceMu      sync.Mutex
	priceResults map[common.Address]*stakeDAOCurrentPriceResult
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
	apiRecords  stakeDAOAPIRecords
	fixed       *stakeDAOFixedPrices
	fixedSource prices.SnapshotSource
	strict      bool
	// Only the opt-in manual current-price mode may accept an API observation
	// later than the preparation block. Its original timestamp stays public.
	allowCurrentAPI bool
	now             func() time.Time
}

func newStakeDAOPrices(base prices.Provider) *stakeDAOPrices {
	p := &stakeDAOPrices{base: base, PriceCache: prices.NewMemoryStore(), api: newStakeDAOAPIChain(), now: time.Now, ema: newStakeDAOEMAStore()}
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
		q, found, err := p.cachedEMA(ctx, key)
		if err != nil || found {
			return q, found, err
		}
		// An EMA rejection may have selected an approved current API quote.
		q, found, err = p.PriceCache.Get(ctx, key)
		return q, found && stakeDAOAPIQuote(key, q) && p.validCachedQuote(ctx, key, q), err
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
	if ctx.Value(stakeDAOOnchainOnlyKey{}) == true {
		if key.ChainID == 1 && stakeDAOIsEMAToken(key.Address) {
			return p.emaPrice(ctx, key)
		}
		q, found, err := p.cached(ctx, key)
		if stakeDAOAPIQuote(key, q) {
			return prices.Quote{}, false, err
		}
		return q, found, err
	}
	q, found, err := p.cached(ctx, key)
	if err != nil || found {
		if err == nil && found && key.ChainID == 1 && stakeDAOIsEMAToken(key.Address) && !stakeDAOAPIQuote(key, q) {
			return p.emaPrice(ctx, key)
		}
		return q, found, err
	}
	if cycle, ok := ctx.Value(stakeDAOAPICycleKey{}).(*stakeDAOAPICycle); ok && !p.strict && p.api != nil &&
		key.ChainID == 1 && stakeDAOAPIAddress(key.Address) && ctx.Value(stakeDAOAPIFetchKey{}) == true {
		return p.currentPrice(ctx, key, cycle)
	}
	if key.ChainID == 1 && stakeDAOIsEMAToken(key.Address) {
		return p.emaPrice(ctx, key)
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

// Enable HTTP dependencies only while resolving a snapshot, not during cache reads.
type stakeDAOContractPriceSource struct{ *prices.ContractSource }

func (s stakeDAOContractPriceSource) FetchAt(ctx context.Context, chainID int64, tokens []common.Address, snapshot prices.Snapshot) (map[common.Address]prices.Quote, error) {
	return s.ContractSource.FetchAt(context.WithValue(ctx, stakeDAOAPIFetchKey{}, true), chainID, tokens, snapshot)
}

func (p *stakeDAOPrices) cachedAPIPrices(ctx context.Context, chainID int64) []dto.APIPriceCheck {
	var checks []dto.APIPriceCheck
	for _, token := range stakeDAOAllAPITokens() {
		q, err := p.GetTokenQuote(ctx, token, chainID)
		if err == nil && stakeDAOAPIQuote(prices.TokenKey{ChainID: chainID, Address: token}, q) {
			usd, updated, validUntil := q.USD.String(), q.UpdatedAt, q.ValidUntil
			check := dto.APIPriceCheck{Token: token, Source: q.Source, Status: "cache_hit", USD: &usd, UpdatedAt: &updated, ValidUntil: &validUntil}
			original := p.apiCheck(token, q)
			check.FetchedAt, check.OnchainReason = original.FetchedAt, original.OnchainReason
			annotateAPIFreshness(&check, p.now())
			checks = append(checks, check)
		}
	}
	return checks
}
