package prices

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

var ErrPriceUnavailable = errors.New("token USD price unavailable")

type TokenKey struct {
	ChainID int64
	Address common.Address
}

type Quote struct {
	USD       decimal.Decimal
	UpdatedAt time.Time
	// Provenance is optional for older/custom sources. Zero block means unknown.
	Source         string
	SourceContract common.Address
	BlockNumber    uint64
	Components     []common.Address
	// ValidUntil bounds the oracle validity of a derived quote, independently
	// of the cache refresh interval. Zero preserves sources without this field.
	ValidUntil time.Time
}

// Store is the boundary for replacing the in-memory map with Redis later.
type Store interface {
	Get(context.Context, TokenKey) (Quote, bool, error)
	Set(context.Context, TokenKey, Quote) error
}

type MemoryStore struct {
	mu     sync.RWMutex
	quotes map[TokenKey]Quote
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{quotes: make(map[TokenKey]Quote)} }

func (m *MemoryStore) Get(ctx context.Context, key TokenKey) (Quote, bool, error) {
	if err := ctx.Err(); err != nil {
		return Quote{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	quote, ok := m.quotes[key]
	quote.Components = append([]common.Address(nil), quote.Components...)
	return quote, ok, nil
}

func (m *MemoryStore) Set(ctx context.Context, key TokenKey, quote Quote) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if key.ChainID <= 0 || key.Address == (common.Address{}) || !quote.USD.IsPositive() || quote.UpdatedAt.IsZero() {
		return errors.New("invalid token price quote")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	quote.Components = append([]common.Address(nil), quote.Components...)
	m.quotes[key] = quote
	return nil
}

type Source interface {
	Fetch(context.Context, int64, []common.Address) (map[common.Address]Quote, error)
}

type Provider interface {
	EnsurePrices(context.Context, int64, []common.Address) error
	GetTokenPrice(context.Context, common.Address, int64) (decimal.Decimal, error)
}

// TokenPriceService is shared between platform services for the application's lifetime.
// Reads use the store only. EnsurePrices batches the missing or expired quotes.
type TokenPriceService struct {
	store   Store
	source  Source
	maxAge  time.Duration
	now     func() time.Time
	refresh chan struct{}
}

func NewTokenPriceService(store Store, source Source) *TokenPriceService {
	return &TokenPriceService{store: store, source: source, maxAge: 15 * time.Minute, now: time.Now, refresh: make(chan struct{}, 1)}
}

// NewSnapshotPriceService isolates diagnostic quotes from the application's
// current-price cache. Freshness is evaluated at the requested block's time,
// so a historical comparison never substitutes today's price or expires merely
// because the block is old. Oracle validity is still checked by ContractSource.
func NewSnapshotPriceService(timestamp uint64) *TokenPriceService {
	store := NewMemoryStore()
	s := NewTokenPriceService(store, NewContractSource(store))
	s.now = func() time.Time { return time.Unix(int64(timestamp), 0) }
	return s
}

func (s *TokenPriceService) GetTokenPrice(ctx context.Context, token common.Address, chainID int64) (decimal.Decimal, error) {
	quote, err := s.GetTokenQuote(ctx, token, chainID)
	return quote.USD, err
}

// GetTokenQuote exposes the same validated cache entry, without extra RPC.
func (s *TokenPriceService) GetTokenQuote(ctx context.Context, token common.Address, chainID int64) (Quote, error) {
	quote, found, err := s.store.Get(ctx, TokenKey{ChainID: chainID, Address: token})
	if err != nil {
		return Quote{}, err
	}
	age := s.now().Sub(quote.UpdatedAt)
	if !found || !quote.USD.IsPositive() || age > s.maxAge || age < -time.Minute || (!quote.ValidUntil.IsZero() && !s.now().Before(quote.ValidUntil)) {
		return Quote{}, fmt.Errorf("%w: chain %d token %s", ErrPriceUnavailable, chainID, token.Hex())
	}
	return quote, nil
}

func (s *TokenPriceService) EnsurePrices(ctx context.Context, chainID int64, tokens []common.Address) error {
	return s.ensurePrices(ctx, chainID, tokens, nil)
}

// EnsurePricesAt uses the caller's already verified RPC connection and fixed
// block. Cache hits require no RPC. The regular Provider remains compatible.
func (s *TokenPriceService) EnsurePricesAt(ctx context.Context, chainID int64, tokens []common.Address, snapshot Snapshot) error {
	return s.ensurePrices(ctx, chainID, tokens, &snapshot)
}

func (s *TokenPriceService) ensurePrices(ctx context.Context, chainID int64, tokens []common.Address, snapshot *Snapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if chainID <= 0 {
		return errors.New("invalid price chain ID")
	}
	select {
	case s.refresh <- struct{}{}:
		defer func() { <-s.refresh }()
	case <-ctx.Done():
		return ctx.Err()
	}
	missing := make([]common.Address, 0, len(tokens))
	seen := make(map[common.Address]bool)
	for _, token := range tokens {
		if token == (common.Address{}) || seen[token] {
			continue
		}
		seen[token] = true
		if _, err := s.GetTokenPrice(ctx, token, chainID); err != nil {
			if !errors.Is(err, ErrPriceUnavailable) {
				return err
			}
			missing = append(missing, token)
		} else if snapshot != nil && snapshot.Observe != nil {
			snapshot.Observe(Resolution{Token: token, BlockNumber: snapshot.Block, Route: PriceRoute(token), Status: "cache_hit"})
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if s.source == nil {
		return ErrPriceUnavailable
	}
	var quotes map[common.Address]Quote
	var fetchErr error
	if source, ok := s.source.(SnapshotSource); ok && snapshot != nil {
		quotes, fetchErr = source.FetchAt(ctx, chainID, missing, *snapshot)
	} else {
		quotes, fetchErr = s.source.Fetch(ctx, chainID, missing)
	}
	storeCtx := ctx
	if ctx.Err() != nil && len(quotes) > 0 {
		// A bounded resolver may return valid completed quotes at its deadline.
		// Keep those results without extending any price/validity timestamps.
		var cancel context.CancelFunc
		storeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
	}
	for _, token := range missing {
		if quote, ok := quotes[token]; ok {
			if err := s.store.Set(storeCtx, TokenKey{ChainID: chainID, Address: token}, quote); err != nil {
				return err
			}
		}
	}
	if fetchErr != nil {
		return fetchErr
	}
	for _, token := range missing {
		if _, err := s.GetTokenPrice(ctx, token, chainID); err != nil {
			return err
		}
	}
	return nil
}
