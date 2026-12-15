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

// Only these reviewed base-token identities use HTTP. Curve pool models and
// all other onchain routes are unchanged. Strict snapshots bypass this adapter.
var stakeDAOAPIBaseTokens = []common.Address{
	common.HexToAddress("0x2a8e1e676ec238d8a992307b495b45b3feaa5e86"), // OUSD
	common.HexToAddress("0xca83dde9c22254f58e771be5e157773212acbac3"), // VUSD
	common.HexToAddress("0xbc6da0fe9ad5f3b0d58160288917aa56653660e9"), // alUSD
	common.HexToAddress("0x0d86883faf4ffd7aeb116390af37746f45b6f378"), // USD3
}

const stakeDAOPriceMaxAge = 15 * time.Minute

type stakeDAOPriceEvidenceKey struct{}
type stakeDAOAPICycleKey struct{}
type stakeDAOAPIFetchKey struct{}
type stakeDAOAPICycle struct {
	once    sync.Once
	ctx     context.Context
	chainID int64
}

// PriceCache stores Quote, not the timestamp-free floats used by legacy Curve.
// Cache reads never issue HTTP. Only an EnsurePricesAt cycle may fetch misses.
type stakeDAOPrices struct {
	base       prices.Provider
	PriceCache *prices.MemoryStore
	api        prices.Source
	contracts  *prices.TokenPriceService
	now        func() time.Time
}

func newStakeDAOPrices(base prices.Provider) *stakeDAOPrices {
	p := &stakeDAOPrices{base: base, PriceCache: prices.NewMemoryStore(), api: prices.NewLlamaSource(nil), now: time.Now}
	p.contracts = prices.NewTokenPriceService(p, stakeDAOContractPriceSource{prices.NewContractSource(p)})
	return p
}
func validStakeDAOQuote(q prices.Quote, now time.Time) bool {
	age := now.Sub(q.UpdatedAt)
	return q.USD.IsPositive() && !q.UpdatedAt.IsZero() && age >= -time.Minute && age <= stakeDAOPriceMaxAge && (q.ValidUntil.IsZero() || now.Before(q.ValidUntil))
}
func (p *stakeDAOPrices) cached(ctx context.Context, key prices.TokenKey) (prices.Quote, bool, error) {
	if err := ctx.Err(); err != nil {
		return prices.Quote{}, false, err
	}
	if provider, ok := p.base.(quoteProvider); ok {
		q, err := provider.GetTokenQuote(ctx, key.Address, key.ChainID)
		if err == nil && validStakeDAOQuote(q, p.now()) {
			return q, true, nil
		}
	}
	q, found, err := p.PriceCache.Get(ctx, key)
	if err != nil {
		return q, false, err
	}
	return q, found && validStakeDAOQuote(q, p.now()), nil
}
func (p *stakeDAOPrices) Get(ctx context.Context, key prices.TokenKey) (prices.Quote, bool, error) {
	q, found, err := p.cached(ctx, key)
	if err != nil || found {
		return q, found, err
	}
	approved := false
	for _, token := range stakeDAOAPIBaseTokens {
		if key.Address == token {
			approved = true
			break
		}
	}
	if cycle, ok := ctx.Value(stakeDAOAPICycleKey{}).(*stakeDAOAPICycle); ok && approved && key.ChainID == 1 && ctx.Value(stakeDAOAPIFetchKey{}) == true {
		cycle.once.Do(func() { p.fetchBasePrices(cycle.ctx, cycle.chainID) })
		return p.cached(ctx, key)
	}
	return q, false, nil
}
func (p *stakeDAOPrices) Set(ctx context.Context, key prices.TokenKey, q prices.Quote) error {
	if !validStakeDAOQuote(q, p.now()) {
		return prices.ErrPriceUnavailable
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
	cycle := &stakeDAOAPICycle{ctx: ctx, chainID: chainID}
	return p.contracts.EnsurePricesAt(context.WithValue(ctx, stakeDAOAPICycleKey{}, cycle), chainID, tokens, snapshot)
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
			validUntil := updated.Add(stakeDAOPriceMaxAge)
			check.ValidUntil = &validUntil
			value := q.USD.String()
			check.USD = &value
			if validStakeDAOQuote(q, p.now()) {
				q.Source = "defillama_current"
				q.SourceContract = common.Address{}
				q.BlockNumber = 0
				q.Components = nil
				q.ValidUntil = q.UpdatedAt.Add(stakeDAOPriceMaxAge)
				if err := p.PriceCache.Set(ctx, prices.TokenKey{ChainID: chainID, Address: token}, q); err == nil {
					check.Status, check.Reason = "available", ""
				}
			} else {
				check.Reason = "api_quote_invalid_stale_or_future"
			}
		} else if fetchErr != nil {
			check.Reason = "api_unavailable"
		}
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
	for _, token := range stakeDAOAPIBaseTokens {
		q, err := p.GetTokenQuote(ctx, token, chainID)
		if err == nil && q.Source == "defillama_current" {
			usd, updated, validUntil := q.USD.String(), q.UpdatedAt, q.ValidUntil
			checks = append(checks, dto.APIPriceCheck{Token: token, Source: q.Source, Status: "cache_hit", USD: &usd, UpdatedAt: &updated, ValidUntil: &validUntil})
		}
	}
	return checks
}
