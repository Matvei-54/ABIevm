package stakedao

import (
	"context"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
)

// Informational current prices only. Historical/strict requests use their
// isolated ContractSource. BOLD uses a separate onchain-first fallback below;
// no other token/source receives the one-hour policy.
var stakeDAOAPIBaseTokens = []common.Address{
	common.HexToAddress("0x2a8e1e676ec238d8a992307b495b45b3feaa5e86"), // OUSD
	common.HexToAddress("0xca83dde9c22254f58e771be5e157773212acbac3"), // VUSD
	common.HexToAddress("0xbc6da0fe9ad5f3b0d58160288917aa56653660e9"), // alUSD
	common.HexToAddress("0x0d86883faf4ffd7aeb116390af37746f45b6f378"), // USD3
}

const stakeDAOPriceMaxAge = 15 * time.Minute
const stakeDAOAPIMaxAge = 60 * time.Minute
const stakeDAOAPIFreshAge = 15 * time.Minute
const stakeDAOAPISource = "defillama_current"

func stakeDAOAPIAddress(token common.Address) bool {
	// BOLD has its own onchain-first fallback; it is deliberately excluded
	// from the eager four-token HTTP batch above.
	if token == boldRouteToken {
		return true
	}
	for _, approved := range stakeDAOAPIBaseTokens {
		if token == approved {
			return true
		}
	}
	return false
}
func stakeDAOAPIQuote(key prices.TokenKey, q prices.Quote) bool {
	return key.ChainID == 1 && stakeDAOAPIAddress(key.Address) && q.Source == stakeDAOAPISource
}
func validStakeDAOQuoteFor(key prices.TokenKey, q prices.Quote, now time.Time) bool {
	maxAge := stakeDAOPriceMaxAge
	if stakeDAOAPIQuote(key, q) {
		maxAge = stakeDAOAPIMaxAge
	}
	age := now.Sub(q.UpdatedAt)
	return q.USD.IsPositive() && !q.UpdatedAt.IsZero() && age >= -time.Minute && age < maxAge && (q.ValidUntil.IsZero() || now.Before(q.ValidUntil))
}
func annotateAPIFreshness(check *dto.APIPriceCheck, now time.Time) {
	check.MaxAgeSeconds = int64(stakeDAOAPIMaxAge / time.Second)
	if check.UpdatedAt == nil || check.UpdatedAt.IsZero() {
		check.FreshnessStatus = "unavailable"
		return
	}
	age := now.Sub(*check.UpdatedAt)
	seconds := max(int64(0), int64(age/time.Second))
	check.AgeSeconds = &seconds
	switch {
	case age < -time.Minute:
		check.FreshnessStatus = "invalid"
	case age >= stakeDAOAPIMaxAge || check.ValidUntil != nil && !now.Before(*check.ValidUntil):
		check.FreshnessStatus = "expired"
	case age <= stakeDAOAPIFreshAge:
		check.FreshnessStatus = "fresh"
	default:
		check.FreshnessStatus = "delayed"
	}
}

// The shared engine's UpdatedAt is also its 15-minute cache clock. This private
// store view supplies the calculation time for an already policy-validated API
// observation; the original observation remains unchanged in PriceCache and in
// every public GetTokenQuote/diagnostic. ValidUntil is NEVER extended: it is
// still bounded by the original API timestamp + one hour. Derived LP quotes
// therefore retain their normal short cache life and the component deadline.
type stakeDAOEngineQuotes struct{ prices *stakeDAOPrices }

func (v stakeDAOEngineQuotes) Get(ctx context.Context, key prices.TokenKey) (prices.Quote, bool, error) {
	q, found, err := v.prices.Get(ctx, key)
	if err != nil || !found || !stakeDAOAPIQuote(key, q) {
		return q, found, err
	}
	cycle, ok := ctx.Value(stakeDAOAPICycleKey{}).(*stakeDAOAPICycle)
	if !ok || cycle.snapshot.Block == 0 || cycle.snapshot.Timestamp == 0 {
		return q, found, err
	}
	calculationTime := time.Unix(int64(cycle.snapshot.Timestamp), 0)
	// Current HTTP quotes must not leak into a requested older calculation.
	if !v.prices.allowCurrentAPI && q.UpdatedAt.After(calculationTime.Add(time.Minute)) {
		return prices.Quote{}, false, nil
	}
	deadline := q.UpdatedAt.Add(stakeDAOAPIMaxAge)
	if q.ValidUntil.IsZero() || deadline.Before(q.ValidUntil) {
		q.ValidUntil = deadline
	}
	if !v.prices.now().Before(q.ValidUntil) {
		return prices.Quote{}, false, nil
	}
	// Persist the ORIGINAL record before constructing the engine-only view.
	if err := v.prices.PriceCache.Set(ctx, key, q); err != nil {
		return prices.Quote{}, false, err
	}
	q.UpdatedAt = calculationTime
	return q, true, nil
}
func (v stakeDAOEngineQuotes) Set(ctx context.Context, key prices.TokenKey, q prices.Quote) error {
	if stakeDAOAPIQuote(key, q) {
		original, found, err := v.prices.PriceCache.Get(ctx, key)
		if err != nil {
			return err
		}
		if !found || !stakeDAOAPIQuote(key, original) || !original.USD.Equal(q.USD) || !validStakeDAOQuoteFor(key, original, v.prices.now()) {
			return prices.ErrPriceUnavailable
		}
		// The engine-only cache clock must never overwrite source provenance.
		return nil
	}
	return v.prices.Set(ctx, key, q)
}
