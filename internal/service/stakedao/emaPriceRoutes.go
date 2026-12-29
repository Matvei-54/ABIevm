package stakedao

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/shopspring/decimal"
)

const stakeDAOEMASource = "stakedao_curve_ema_usd"
const stakeDAOEMAMaxAge = 2 * time.Hour
const stakeDAOEMAAnchorMaxAge = 25 * time.Hour

type stakeDAOEMAEvidenceKey struct{}

type stakeDAOEMARoute struct {
	token, pool, anchor, feed    common.Address
	targetIndex                  int
	indexed                      bool
	codeHash, implementationHash common.Hash
	implementation               common.Address
	anchorDescription            string
}

// Exact reviewed deployments. Plain pools' immutable initialization rates were
// checked as [1e18,1e18]; see BASE_TOKEN_SOURCES_RU.md and CVXCRV_PRICE_ROUTE_RU.md. Runtime
// hashes prevent applying that review to another implementation/deployment.
var stakeDAOEMARoutes = []stakeDAOEMARoute{
	{token: common.HexToAddress("0x64351fc9810adad17a690e4e1717df5e7e085160"), pool: common.HexToAddress("0xa4c567c662349bec3d0fb94c4e7f85ba95e208e4"), anchor: common.HexToAddress("0xc02aaa39b223fe8d0a0e5c4f27ead9083c756cc2"), feed: common.HexToAddress("0x5f4ec3df9cbd43714fe2740f5e3616155c5b8419"), targetIndex: 0, codeHash: common.HexToHash("0x148d1345059482faa8834aff0630c9a4b47393df8edf9d99605b8f2f04752f62"), implementation: common.HexToAddress("0xc629a01ec23ab04e1050500a3717a2a5c0701497"), implementationHash: common.HexToHash("0x992effe83a11d642ce410a6512930f6d6d535c0ad99c3bebd3d9f447aae2ce06"), anchorDescription: "ETH / USD"},
	{token: common.HexToAddress("0xab5eb14c09d416f0ac63661e57edb7aecdb9befa"), pool: common.HexToAddress("0x9a9e2e70919c75d80aaaa1d483c46cdbb8ac4d1b"), anchor: common.HexToAddress("0xcacd6fd266af91b8aed52accc382b4e165586e29"), feed: common.HexToAddress("0x62a897c3e81d809c7444bb63d7d51e1f2ebb6c3d"), targetIndex: 1, indexed: true, codeHash: common.HexToHash("0x7f4c3ec49492138424d746f00a5eee1dcbacd761d0837a5e42568735288644ca"), anchorDescription: "frxUSD / USD"},
	{token: common.HexToAddress("0x856c4efb76c1d1ae02e20ceb03a2a6a08b0b8dc3"), pool: common.HexToAddress("0xcc7d5785ad5755b6164e21495e07adb0ff11c2a8"), anchor: common.HexToAddress("0xc02aaa39b223fe8d0a0e5c4f27ead9083c756cc2"), feed: common.HexToAddress("0x5f4ec3df9cbd43714fe2740f5e3616155c5b8419"), targetIndex: 0, indexed: true, codeHash: common.HexToHash("0x8b33e4c54cca2b340c5ac61ac287ecd06cfab84979e63c1260683abcc06f8138"), anchorDescription: "ETH / USD"},
	{token: common.HexToAddress("0x62b9c7356a2dc64a1969e19c23e4f579f9810aa7"), pool: common.HexToAddress("0x971add32ea87f10bd192671630be3be8a11b8623"), anchor: common.HexToAddress("0xd533a949740bb3306d119cc777fa900ba034cd52"), feed: common.HexToAddress("0xda0da298550e8e449b935cea865c8100f3ca1b73"), targetIndex: 1, indexed: false, codeHash: common.HexToHash("0x148d1345059482faa8834aff0630c9a4b47393df8edf9d99605b8f2f04752f62"), implementation: common.HexToAddress("0xc629a01ec23ab04e1050500a3717a2a5c0701497"), implementationHash: common.HexToHash("0x992effe83a11d642ce410a6512930f6d6d535c0ad99c3bebd3d9f447aae2ce06"), anchorDescription: "CRV / USD"},
}

const stakeDAOEMAABI = `[
{"type":"function","name":"coins","inputs":[{"type":"uint256"}],"outputs":[{"type":"address"}]},
{"type":"function","name":"balances","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"decimals","inputs":[],"outputs":[{"type":"uint8"}]},
{"type":"function","name":"N_COINS","inputs":[],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"stored_rates","inputs":[],"outputs":[{"type":"uint256[]"}]},
{"type":"function","name":"price_oracle","inputs":[],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"price_oracle","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"ma_last_time","inputs":[],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"ma_exp_time","inputs":[],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"description","inputs":[],"outputs":[{"type":"string"}]},
{"type":"function","name":"latestRoundData","inputs":[],"outputs":[{"type":"uint80"},{"type":"int256"},{"type":"uint256"},{"type":"uint256"},{"type":"uint80"}]}
]`

var stakeDAOEMAMethods = func() abi.ABI {
	a, err := abi.JSON(strings.NewReader(stakeDAOEMAABI))
	if err != nil {
		panic(err)
	}
	return a
}()

type stakeDAOEMAResult struct {
	quote      prices.Quote
	diagnostic dto.EMARouteDiagnostic
	err        error
	done       chan struct{}
}
type stakeDAOEMAStore struct {
	mu      sync.RWMutex
	routes  map[common.Address]stakeDAOEMARoute
	records map[common.Address]stakeDAOEMAResult
}

func newStakeDAOEMAStore() *stakeDAOEMAStore {
	s := &stakeDAOEMAStore{routes: make(map[common.Address]stakeDAOEMARoute), records: make(map[common.Address]stakeDAOEMAResult)}
	for _, r := range stakeDAOEMARoutes {
		s.routes[r.token] = r
	}
	return s
}

func stakeDAOIsEMAToken(token common.Address) bool {
	for _, r := range stakeDAOEMARoutes {
		if r.token == token {
			return true
		}
	}
	return false
}

// Strict calculations use the same local onchain routes and no application/API
// cache. Avoid TokenPriceService's wall-clock check for historical snapshots.
func newStakeDAOSnapshotPrices(timestamp uint64) *stakeDAOPrices {
	p := newStakeDAOPrices(nil)
	p.api, p.strict = nil, true
	p.now = func() time.Time { return time.Unix(int64(timestamp), 0) }
	return p
}

func (p *stakeDAOPrices) cachedEMA(ctx context.Context, key prices.TokenKey) (prices.Quote, bool, error) {
	record, found, err := p.cachedEMARecord(ctx, key)
	return record.quote, found, err
}

func (p *stakeDAOPrices) cachedEMARecord(ctx context.Context, key prices.TokenKey) (stakeDAOEMAResult, bool, error) {
	if err := ctx.Err(); err != nil {
		return stakeDAOEMAResult{}, false, err
	}
	p.ema.mu.RLock()
	record, ok := p.ema.records[key.Address]
	p.ema.mu.RUnlock()
	record.quote.Components = append([]common.Address(nil), record.quote.Components...)
	return record, ok && p.validCachedQuote(ctx, key, record.quote), nil
}

func emitStakeDAOEMA(ctx context.Context, diagnostic dto.EMARouteDiagnostic) {
	if sink, ok := ctx.Value(stakeDAOEMAEvidenceKey{}).(func(dto.EMARouteDiagnostic)); ok {
		sink(diagnostic)
	}
}

func (p *stakeDAOPrices) emaPrice(ctx context.Context, key prices.TokenKey) (prices.Quote, bool, error) {
	record, found, cacheErr := p.cachedEMARecord(ctx, key)
	if cacheErr != nil {
		return prices.Quote{}, false, cacheErr
	}
	cycle, ok := ctx.Value(stakeDAOAPICycleKey{}).(*stakeDAOAPICycle)
	if found && ok && (record.quote.UpdatedAt.After(time.Unix(int64(cycle.snapshot.Timestamp), 0).Add(time.Minute)) || !time.Unix(int64(cycle.snapshot.Timestamp), 0).Before(record.quote.ValidUntil)) {
		found = false
	}
	if found {
		d := record.diagnostic
		d.CacheHit = true
		if ok {
			d.RequestedBlockNumber = cycle.snapshot.Block
			d.AgeReferenceTimestamp = cycle.snapshot.Timestamp
			if d.ObservationTimestamp != nil {
				age := int64(cycle.snapshot.Timestamp) - int64(*d.ObservationTimestamp)
				d.ObservationAge = &age
			}
			if d.Anchor != nil {
				anchor := *d.Anchor
				anchor.AgeSeconds = int64(cycle.snapshot.Timestamp) - int64(anchor.UpdatedAt)
				d.Anchor = &anchor
			}
		}
		emitStakeDAOEMA(ctx, d)
		return record.quote, true, nil
	}
	if !ok || ctx.Value(stakeDAOAPIFetchKey{}) != true {
		return prices.Quote{}, false, nil
	}
	cycle.emaMu.Lock()
	if cycle.emaResults == nil {
		cycle.emaResults = make(map[common.Address]*stakeDAOEMAResult)
	}
	entry, exists := cycle.emaResults[key.Address]
	if !exists {
		entry = &stakeDAOEMAResult{done: make(chan struct{})}
		cycle.emaResults[key.Address] = entry
	}
	cycle.emaMu.Unlock()
	if !exists {
		route := p.ema.routes[key.Address]
		entry.quote, entry.diagnostic, entry.err = readStakeDAOEMA(ctx, cycle.snapshot, route)
		if entry.err == nil {
			if p.fixed != nil {
				entry.err = p.Set(ctx, key, entry.quote)
			} else {
				entry.err = p.PriceCache.Set(ctx, key, entry.quote)
			}
			if entry.err == nil {
				p.ema.mu.Lock()
				p.ema.records[key.Address] = *entry
				p.ema.mu.Unlock()
			} else {
				entry.diagnostic.Status, entry.diagnostic.Reason = "interrupted", "ema_cache_write_canceled"
			}
		}
		close(entry.done)
	}
	select {
	case <-entry.done:
		emitStakeDAOEMA(ctx, entry.diagnostic)
		return entry.quote, entry.err == nil, entry.err
	case <-ctx.Done():
		return prices.Quote{}, false, ctx.Err()
	}
}

type stakeDAOEMAReader struct {
	ctx      context.Context
	snapshot prices.Snapshot
	d        *dto.EMARouteDiagnostic
}

func (r stakeDAOEMAReader) reject(reason string) error {
	r.d.Reason = reason
	return fmt.Errorf("%w: %s", prices.ErrPriceUnavailable, reason)
}
func (r stakeDAOEMAReader) rpcError(err error) error {
	var httpErr rpc.HTTPError
	var netErr net.Error
	var rpcErr rpc.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		r.d.Status, r.d.Reason = "interrupted", "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		r.d.Status, r.d.Reason = "interrupted", "canceled"
	case errors.As(err, &httpErr):
		r.d.Reason, r.d.HTTPStatus = "rpc_http_error", httpErr.StatusCode
		return fmt.Errorf("%w: %w", prices.ErrPriceRPCUnavailable, err)
	case errors.As(err, &netErr):
		r.d.Reason = "rpc_transport_error"
		return fmt.Errorf("%w: %w", prices.ErrPriceRPCUnavailable, err)
	case errors.As(err, &rpcErr):
		r.d.Reason, r.d.RPCCode = "rpc_error", rpcErr.ErrorCode()
	default:
		r.d.Reason = "ema_contract_call_failed"
	}
	return err
}
func (r stakeDAOEMAReader) call(target common.Address, method string, args ...any) ([]any, error) {
	r.d.FailedContract, r.d.FailedMethod = target, stakeDAOEMAMethods.Methods[method].Sig
	data, err := stakeDAOEMAMethods.Pack(method, args...)
	if err != nil {
		return nil, r.reject("ema_invalid_arguments")
	}
	data, err = r.snapshot.Caller.CallContract(r.ctx, ethereum.CallMsg{To: &target, Data: data}, new(big.Int).SetUint64(r.snapshot.Block))
	if err != nil {
		return nil, r.rpcError(err)
	}
	values, err := stakeDAOEMAMethods.Unpack(method, data)
	if err != nil {
		return nil, r.reject("ema_invalid_abi_data")
	}
	return values, nil
}
func (r stakeDAOEMAReader) uint(target common.Address, method string, args ...any) (*big.Int, error) {
	v, err := r.call(target, method, args...)
	if err != nil {
		return nil, err
	}
	return v[0].(*big.Int), nil
}
func (r stakeDAOEMAReader) checkCode(target common.Address, expected common.Hash) error {
	r.d.FailedContract, r.d.FailedMethod = target, "eth_getCode"
	reader, ok := r.snapshot.Caller.(interface {
		CodeAt(context.Context, common.Address, *big.Int) ([]byte, error)
	})
	if !ok {
		return r.reject("ema_code_reader_unavailable")
	}
	code, err := reader.CodeAt(r.ctx, target, new(big.Int).SetUint64(r.snapshot.Block))
	if err != nil {
		return r.rpcError(err)
	}
	if len(code) == 0 || crypto.Keccak256Hash(code) != expected {
		return r.reject("ema_unreviewed_code")
	}
	return nil
}

func readStakeDAOEMA(ctx context.Context, snapshot prices.Snapshot, route stakeDAOEMARoute) (q prices.Quote, d dto.EMARouteDiagnostic, err error) {
	d = dto.EMARouteDiagnostic{Token: route.token, Pool: route.pool, Source: stakeDAOEMASource, BlockNumber: snapshot.Block, RequestedBlockNumber: snapshot.Block, AgeReferenceTimestamp: snapshot.Timestamp, Status: "unavailable", MaxObservationAge: int64(stakeDAOEMAMaxAge / time.Second), MinimumSideUSD: "100000"}
	if route.targetIndex == 0 {
		d.Formula = "anchor_usd / (ema_raw / 1e18)"
	} else {
		d.Formula = "anchor_usd * (ema_raw / 1e18)"
	}
	r := stakeDAOEMAReader{ctx: ctx, snapshot: snapshot, d: &d}
	if snapshot.Caller == nil || snapshot.Block == 0 || snapshot.Timestamp == 0 || snapshot.Timestamp > uint64(time.Now().Add(time.Minute).Unix()) {
		err = r.reject("ema_invalid_snapshot")
		return
	}
	if err = r.checkCode(route.pool, route.codeHash); err != nil {
		return
	}
	if route.implementation != (common.Address{}) {
		if err = r.checkCode(route.implementation, route.implementationHash); err != nil {
			return
		}
	}
	d.CodeVerified = true
	coins := [2]common.Address{}
	for i := range coins {
		v, e := r.call(route.pool, "coins", big.NewInt(int64(i)))
		if e != nil {
			err = e
			return
		}
		coins[i] = v[0].(common.Address)
	}
	if coins[route.targetIndex] != route.token || coins[1-route.targetIndex] != route.anchor {
		err = r.reject("ema_coin_identity_mismatch")
		return
	}
	for _, coin := range coins {
		v, e := r.call(coin, "decimals")
		if e != nil {
			err = e
			return
		}
		if v[0].(uint8) != 18 {
			err = r.reject("ema_token_decimals_mismatch")
			return
		}
	}
	if route.indexed {
		n, e := r.uint(route.pool, "N_COINS")
		if e != nil {
			err = e
			return
		}
		if n.Cmp(big.NewInt(2)) != 0 {
			err = r.reject("ema_coin_count_mismatch")
			return
		}
		v, e := r.call(route.pool, "stored_rates")
		if e != nil {
			err = e
			return
		}
		rates := v[0].([]*big.Int)
		for _, rate := range rates {
			d.Rates = append(d.Rates, rate.String())
		}
		if len(rates) != 2 || rates[0].Cmp(big.NewInt(1e18)) != 0 || rates[1].Cmp(big.NewInt(1e18)) != 0 {
			err = r.reject("ema_dynamic_rates_unsupported")
			return
		}
		d.Normalization = "verified_ng_fixed_rates"
	} else {
		d.Rates = []string{"1000000000000000000", "1000000000000000000"}
		d.Normalization = "reviewed_immutable_plain_rates"
	}
	window, e := r.uint(route.pool, "ma_exp_time")
	if e != nil {
		err = e
		return
	}
	if !window.IsUint64() || window.Uint64() < 300 || window.Uint64() > 86400 {
		err = r.reject("ema_window_out_of_bounds")
		return
	}
	w := window.Uint64()
	d.WindowSeconds = &w
	packed, e := r.uint(route.pool, "ma_last_time")
	if e != nil {
		err = e
		return
	}
	observedBig := new(big.Int).And(packed, new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1)))
	if !observedBig.IsUint64() {
		err = r.reject("ema_observation_invalid_or_stale")
		return
	}
	observed := observedBig.Uint64()
	d.ObservationTimestamp = &observed
	if observed == 0 || observed > snapshot.Timestamp {
		err = r.reject("ema_observation_invalid_or_stale")
		return
	}
	age := int64(snapshot.Timestamp - observed)
	d.ObservationAge = &age
	if age >= d.MaxObservationAge {
		err = r.reject("ema_observation_invalid_or_stale")
		return
	}
	method := "price_oracle"
	var args []any
	if route.indexed {
		method = "price_oracle0"
		args = []any{big.NewInt(0)}
	}
	raw, e := r.uint(route.pool, method, args...)
	if e != nil {
		err = e
		return
	}
	d.EMARaw = raw.String()
	if raw.Sign() <= 0 {
		err = r.reject("ema_nonpositive_price")
		return
	}
	v, e := r.call(route.feed, "description")
	if e != nil {
		err = e
		return
	}
	if v[0].(string) != route.anchorDescription {
		err = r.reject("ema_anchor_identity_mismatch")
		return
	}
	v, e = r.call(route.feed, "decimals")
	if e != nil {
		err = e
		return
	}
	decimals := v[0].(uint8)
	if decimals != 8 {
		err = r.reject("ema_anchor_decimals_mismatch")
		return
	}
	v, e = r.call(route.feed, "latestRoundData")
	if e != nil {
		err = e
		return
	}
	round, answer, started, updated, answered := v[0].(*big.Int), v[1].(*big.Int), v[2].(*big.Int), v[3].(*big.Int), v[4].(*big.Int)
	if round.Sign() <= 0 || answer.Sign() <= 0 || answered.Cmp(round) < 0 || !started.IsUint64() || started.Sign() <= 0 || !updated.IsUint64() || updated.Sign() <= 0 || started.Cmp(updated) > 0 || updated.Uint64() > snapshot.Timestamp {
		err = r.reject("ema_anchor_round_invalid")
		return
	}
	anchorUSD := decimal.NewFromBigInt(answer, -int32(decimals))
	anchorAge := int64(snapshot.Timestamp - updated.Uint64())
	anchorDeadline := time.Unix(int64(updated.Uint64()), 0).Add(stakeDAOEMAAnchorMaxAge)
	d.Anchor = &dto.EMAAnchor{Token: route.anchor, Feed: route.feed, Decimals: decimals, RoundID: round.String(), USD: anchorUSD.String(), UpdatedAt: updated.Uint64(), AgeSeconds: anchorAge, MaxAge: int64(stakeDAOEMAAnchorMaxAge / time.Second), ValidUntil: anchorDeadline}
	if anchorAge >= d.Anchor.MaxAge {
		err = r.reject("ema_anchor_stale")
		return
	}
	value := decimal.NewFromBigInt(raw, -18)
	if route.targetIndex == 0 {
		value = decimal.NewFromInt(1).DivRound(value, 128)
	}
	value = value.Mul(anchorUSD)
	for i, coin := range coins {
		balance, e := r.uint(route.pool, "balances", big.NewInt(int64(i)))
		if e != nil {
			err = e
			return
		}
		price := anchorUSD
		if coin == route.token {
			price = value
		}
		liquidity := decimal.NewFromBigInt(balance, -18).Mul(price)
		d.Sides = append(d.Sides, dto.EMASide{Token: coin, Decimals: 18, BalanceRaw: balance.String(), ValueUSD: liquidity.String()})
	}
	for _, side := range d.Sides {
		if decimal.RequireFromString(side.ValueUSD).LessThan(decimal.NewFromInt(100000)) {
			err = r.reject("ema_liquidity_below_minimum")
			return
		}
	}
	now := time.Unix(int64(snapshot.Timestamp), 0)
	deadline := now.Add(stakeDAOPriceMaxAge)
	if x := time.Unix(int64(observed), 0).Add(stakeDAOEMAMaxAge); x.Before(deadline) {
		deadline = x
	}
	if anchorDeadline.Before(deadline) {
		deadline = anchorDeadline
	}
	q = prices.Quote{USD: value, UpdatedAt: now, ValidUntil: deadline, Source: stakeDAOEMASource, SourceContract: route.pool, BlockNumber: snapshot.Block, Components: []common.Address{route.anchor}}
	usd := value.String()
	d.USD = &usd
	d.ValidUntil = &deadline
	d.Status = "available"
	d.FailedContract = common.Address{}
	d.FailedMethod = ""
	return
}
