package stakedao

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"
)

const (
	calculationTTL           = 60 * time.Minute
	calculationCapacity      = 8
	calculationMaxBytes      = 8 << 20
	calculationRPCTimeout    = 10 * time.Second
	calculationStepTimeout   = 90 * time.Second
	calculationPriceBudget   = 60 * time.Second
	calculationMaxAttempts   = 3
	DefaultCalculationPrices = 8
	MaxCalculationPrices     = 32
)

var (
	ErrCalculationMissing  = errors.New("calculation_missing_or_expired_restart_prepare")
	ErrCalculationBusy     = errors.New("calculation_already_running")
	ErrCalculationCapacity = errors.New("calculation_memory_capacity_reached")
	ErrCalculationSnapshot = errors.New("calculation_snapshot_changed_restart_prepare")
	ErrCalculationOptions  = errors.New("invalid_calculation_options")
)

// Calculations are an opt-in, process-local test mode. They neither enqueue a
// background job nor change GetPools. All onchain prices use the prepared block;
// non-strict mode may additionally use timestamped current API base quotes.
type CalculationOptions struct {
	Gauges       []common.Address
	BlockNumber  uint64
	StrictPrices bool
	header       *types.Header
}

type calculation struct {
	mu                       sync.Mutex
	network                  string
	created, expires         time.Time
	header                   *types.Header
	raw                      *dto.StakeDAOPoolsResponse
	prices                   *stakeDAOPrices
	tasks                    []dto.StakeDAOCalculationTask
	history                  map[int]dto.StakeDAOTradingYield
	historyAttempts          map[int]int
	evidence                 *dto.StakeDAOPriceResolution
	boldPrice                *dto.BOLDPriceDiagnostic
	boldPriceAttempts        int
	boldConfirmation         *boldConfirmationResult
	boldConfirmationAttempts int
}

type calculationCache struct {
	mu      sync.Mutex
	entries map[string]*calculation
	now     func() time.Time
}

func newCalculationCache() *calculationCache {
	return &calculationCache{entries: make(map[string]*calculation), now: time.Now}
}

func (c *calculationCache) put(entry *calculation) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, previous := range c.entries {
		if !c.now().Before(previous.expires) {
			delete(c.entries, id)
		}
	}
	if len(c.entries) >= calculationCapacity {
		return "", ErrCalculationCapacity
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", errors.New("calculation_identifier_unavailable")
	}
	id := hex.EncodeToString(random[:])
	c.entries[id] = entry
	return id, nil
}

func (c *calculationCache) get(network, id string) (*calculation, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[id]
	if e == nil || e.network != network {
		return nil, ErrCalculationMissing
	}
	if !c.now().Before(e.expires) {
		delete(c.entries, id)
		return nil, ErrCalculationMissing
	}
	return e, nil
}

func (c *calculationCache) remove(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, id)
}

// PrepareCalculation performs only discovery and metadata/reward-rate reads.
// Gauges omitted means the full registry; 1–5 explicit gauges avoid a full scan.
func (s *StakeDAOService) PrepareCalculation(ctx context.Context, network string, options CalculationOptions) (*dto.StakeDAOCalculationResponse, error) {
	if s.calculations == nil {
		return nil, ErrCalculationCapacity
	}
	if len(options.Gauges) > MaxSamplePools {
		return nil, ErrCalculationOptions
	}
	seen := make(map[common.Address]bool)
	for _, gauge := range options.Gauges {
		if gauge == (common.Address{}) || seen[gauge] {
			return nil, ErrCalculationOptions
		}
		seen[gauge] = true
	}
	options.StrictPrices = options.StrictPrices || options.BlockNumber != 0
	var sample *poolSample
	if len(options.Gauges) > 0 {
		sample = &poolSample{gauges: append([]common.Address(nil), options.Gauges...), limit: len(options.Gauges), blockNumber: options.BlockNumber}
	}
	raw, err := s.getPoolsWithMode(ctx, network, sample, &options)
	if err != nil {
		return nil, err
	}
	if _, err := boundedCalculationClone(raw); err != nil {
		return nil, err
	}
	provider := newStakeDAOCalculationPrices(raw.BlockNumber, raw.BlockTimestamp, options.StrictPrices)
	now := s.calculations.now()
	entry := &calculation{network: network, created: now, expires: now.Add(calculationTTL),
		header: options.header, raw: raw, prices: provider,
		history: make(map[int]dto.StakeDAOTradingYield), historyAttempts: make(map[int]int)}
	for _, token := range calculationTokens(raw.Pools) {
		entry.tasks = append(entry.tasks, dto.StakeDAOCalculationTask{Resolution: prices.Resolution{
			Token: token, BlockNumber: raw.BlockNumber, Route: prices.PriceRoute(token), Status: "pending"}})
	}
	id, err := s.calculations.put(entry)
	if err != nil {
		return nil, err
	}
	return entry.response(id, "prepared", raw, nil, s.calculations.now())
}

func (s *StakeDAOService) finishCalculationPreparation(ctx context.Context, response *dto.StakeDAOPoolsResponse, header *types.Header) (*dto.StakeDAOPoolsResponse, error) {
	if err := verifyCalculationHeader(ctx, s.client, header); err != nil {
		return nil, err
	}
	s.preparation.header = types.CopyHeader(header)
	response.BlockTimestamp = header.Time
	hash := header.Hash()
	response.BlockHash = &hash
	response.StrictPrices = s.preparation.StrictPrices
	for i := range response.Pools {
		p := &response.Pools[i]
		p.APRStatus, p.APRReasons = "not_calculated", []string{"calculation_pending"}
	}
	return response, nil
}

// CalculatePreparedPools advances only selected missing price roots, then values
// the saved pool reads. Repeating it continues pending/retryable roots. There are
// no pool metadata reads here and no automatic worker. Attempts are bounded.
func (s *StakeDAOService) CalculatePreparedPools(ctx context.Context, network, id string, limit int) (result *dto.StakeDAOCalculationResponse, err error) {
	config, ok := s.networks[network]
	if !ok {
		return nil, ErrUnsupportedNetwork
	}
	if limit < 1 || limit > MaxCalculationPrices {
		return nil, ErrCalculationOptions
	}
	if s.calculations == nil {
		return nil, ErrCalculationMissing
	}
	e, err := s.calculations.get(network, id)
	if err != nil {
		return nil, err
	}
	if !e.mu.TryLock() {
		return nil, ErrCalculationBusy
	}
	defer e.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, calculationStepTimeout)
	defer cancel()
	progress := newLoadProgress(slog.Default(), network, false)
	ctx = context.WithValue(ctx, progressContextKey{}, progress)
	finish := progress.watch(ctx, 15*time.Second)
	defer func() { finish(err) }()
	progress.blockSelection(e.raw.BlockNumber, e.raw.BlockNumber)
	progress.setStage("calculation_dial")
	client, err := s.dial(ctx, config.rpcURL)
	if err != nil {
		return nil, fmt.Errorf("%w: calculation dial: %w", ErrRPCUnavailable, err)
	}
	defer client.Close()
	client = &observedRPC{stakeDAORPC: &calculationRPC{stakeDAORPC: client, timeout: calculationRPCTimeout}, progress: progress}
	chainID, err := client.ChainID(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: calculation chain: %w", ErrRPCUnavailable, err)
	}
	if chainID == nil || chainID.Cmp(big.NewInt(config.chainID)) != 0 {
		return nil, ErrRPCUnavailable
	}
	if err := verifyCalculationHeader(ctx, client, e.header); err != nil {
		if errors.Is(err, ErrCalculationSnapshot) {
			s.calculations.remove(id)
		}
		return nil, err
	}
	worker := &StakeDAOService{client: client, controller: config.controller, chainID: config.chainID,
		prices: e.prices, snapshotTime: e.header.Time, trading: s.trading, boldYield: s.boldYield, diagnostics: true}
	// Copy state before advancing: caller cancellation/final verification failure
	// cannot commit queue progress or replace completed history.
	tasks := append([]dto.StakeDAOCalculationTask(nil), e.tasks...)
	selected := make([]common.Address, 0, limit)
	invalidateCalculationQuotes(ctx, e.prices, config.chainID, tasks)
	// Untouched work first; a broken provider/token cannot monopolize every step.
	for _, status := range []string{"pending", "retryable"} {
		for _, task := range tasks {
			if task.Status == status && len(selected) < limit {
				selected = append(selected, task.Token)
			}
		}
	}
	progress.pricesStarted(min(4, len(selected)))
	last, priceErr := worker.resolvePoolPricesWithBudget(ctx, e.raw.BlockNumber, selected, 4, true, calculationPriceBudget, 20*time.Second)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if priceErr != nil && !errors.Is(priceErr, ErrRPCUnavailable) {
		return nil, priceErr
	}
	if last != nil {
		for _, resolution := range last.Tokens {
			for i := range tasks {
				t := &tasks[i]
				if t.Token != resolution.Token {
					continue
				}
				if resolution.Status == "not_started" {
					continue
				}
				t.Resolution = resolution
				t.Attempts++
				switch {
				case resolution.Status == "available" || resolution.Status == "cache_hit":
					t.Status = "available"
				case calculationRetryable(resolution):
					t.Status = "retryable"
					if t.Attempts >= calculationMaxAttempts {
						t.Status, t.Reason = "unavailable", "retry_limit_reached:"+resolution.Reason
					}
				default:
					t.Status = "unavailable"
				}
			}
		}
	}
	// A requested LP may have resolved another queued root as a dependency.
	// Count that quote too instead of spending the next step's slot on it.
	for i := range tasks {
		if q, priceErr := e.prices.GetTokenQuote(ctx, tasks[i].Token, config.chainID); priceErr == nil {
			tasks[i].Status, tasks[i].Reason = "available", ""
			tasks[i].Contract, tasks[i].Method, tasks[i].HTTPStatus, tasks[i].RPCCode = common.Address{}, "", 0, 0
			if stakeDAOAPIQuote(prices.TokenKey{ChainID: config.chainID, Address: tasks[i].Token}, q) {
				tasks[i].Route = q.Source
			}
		}
	}
	response, err := boundedCalculationClone(e.raw)
	if err != nil {
		return nil, err
	}
	boldPrice, boldPriceAttempts := worker.calculationBOLDPriceDiagnostic(ctx, e, tasks)
	confirmation := worker.applyBOLDConfirmation(ctx, e, tasks)
	if confirmation != nil && confirmation.d.Status == "confirmed" {
		var roots []common.Address
		for i := range tasks {
			t := &tasks[i]
			if t.Token == boldRouteToken {
				if _, priceErr := e.prices.GetTokenQuote(ctx, t.Token, config.chainID); priceErr == nil {
					t.Status, t.Reason, t.Route = "available", "", boldConfirmedSource
					t.Contract, t.Method, t.HTTPStatus, t.RPCCode = common.Address{}, "", 0, 0
				}
			} else if t.Token == boldYieldAsset && t.Status != "available" && t.Attempts < calculationMaxAttempts &&
				(t.Reason == boldClockRouteRejection || t.Status == "pending" || t.Status == "retryable") {
				roots = append(roots, t.Token)
			} else if t.Contract == boldYieldAsset && t.Reason == boldClockRouteRejection {
				t.Status = "pending" // Other LPs may share the newly priced BOLD dependency.
			}
		}
		if len(roots) > 0 {
			extra, refreshErr := worker.resolvePoolPricesWithBudget(ctx, e.raw.BlockNumber, roots, 1, true, 8*time.Second, 10*time.Second)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if refreshErr != nil && !errors.Is(refreshErr, ErrRPCUnavailable) {
				return nil, refreshErr
			}
			if extra != nil {
				for _, v := range extra.Tokens {
					for i := range tasks {
						if tasks[i].Token == v.Token {
							tasks[i].Resolution = v
							tasks[i].Attempts++
							switch {
							case v.Status == "available" || v.Status == "cache_hit":
								tasks[i].Status = "available"
							case calculationRetryable(v):
								tasks[i].Status = "retryable"
								if tasks[i].Attempts >= calculationMaxAttempts {
									tasks[i].Status, tasks[i].Reason = "unavailable", "retry_limit_reached:"+v.Reason
								}
							case v.Status == "not_started":
								tasks[i].Status = "pending"
							default:
								tasks[i].Status = "unavailable"
							}
						}
					}
				}
			}
			last = mergeBOLDConfirmationStep(last, extra, tasks)
		}
		// Also update evidence when BOLD was the only failed root and no LP
		// refresh was needed in this request.
		last = mergeBOLDConfirmationStep(last, nil, tasks)
	} else if confirmation != nil && confirmation.d.Retryable && e.boldConfirmationAttempts < calculationMaxAttempts {
		for i := range tasks {
			if tasks[i].Contract == boldYieldAsset && tasks[i].Reason == boldClockRouteRejection {
				tasks[i].Status = "retryable"
			}
		}
	}
	progress.setStage("trading_history")
	history := make(map[int]dto.StakeDAOTradingYield, len(e.history))
	attempts := make(map[int]int, len(e.historyAttempts))
	for i, v := range e.history {
		history[i] = v
	}
	for i, v := range e.historyAttempts {
		attempts[i] = v
	}
	var historyPools []dto.StakeDAOPool
	var historyIndices []int
	for i := range response.Pools {
		if _, done := history[i]; !done && response.Pools[i].Yield != nil {
			historyPools = append(historyPools, response.Pools[i])
			historyIndices = append(historyIndices, i)
		}
	}
	historyCtx, cancelHistory, _ := loadStageContext(ctx, 20*time.Second, 5*time.Second)
	worker.addTradingHistory(historyCtx, e.header, historyPools)
	for j, p := range historyPools {
		i := historyIndices[j]
		h := p.Yield.Trading
		if len(h.Reasons) == 1 && h.Reasons[0] == "trading_history_budget_exceeded" {
			continue
		}
		attempts[i]++
		if historyCtx.Err() == nil || h.Status == "available" || h.Status == "historical_estimate_available" || attempts[i] >= calculationMaxAttempts {
			history[i] = h
		}
	}
	cancelHistory()
	for i := range response.Pools {
		if h, done := history[i]; done && response.Pools[i].Yield != nil {
			response.Pools[i].Yield.Trading, response.Pools[i].APY = h, h.APY
		}
	}
	progress.setStage("valuation")
	for i := range response.Pools {
		p := &response.Pools[i]
		p.APRStatus, p.APRReasons = "unavailable", nil
		response.Errors = append(response.Errors, worker.valuePool(ctx, p)...)
		response.Errors = append(response.Errors, worker.valueRewards(ctx, p)...)
		setAPRReasons(p, response.Errors)
		worker.valueYieldBreakdown(ctx, p)
		worker.addBOLDHistoricalYield(ctx, e.raw.BlockNumber, p)
		// Quote evidence contains original provider timestamps and expiry. It
		// performs cache reads only; no extra reward-route/metadata diagnostics.
		worker.addCachedPriceDiagnostics(ctx, p)
		if boldPrice != nil && isBOLDPricePool(*p) {
			p.Diagnostics.BOLDPrice = boldPrice
		}
		if confirmation != nil && isBOLDPricePool(*p) {
			p.Diagnostics.BOLDConfirmation = &confirmation.d
		}
	}
	// A quote can expire while the separately bounded history stage runs.
	// Valuation has just checked the cache again; keep queue evidence consistent.
	invalidateCalculationQuotes(ctx, e.prices, config.chainID, tasks)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	progress.setStage("verify_snapshot")
	if err := verifyCalculationHeader(ctx, client, e.header); err != nil {
		if errors.Is(err, ErrCalculationSnapshot) {
			s.calculations.remove(id)
		}
		return nil, err
	}
	if !s.calculations.now().Before(e.expires) {
		s.calculations.remove(id)
		return nil, ErrCalculationMissing
	}
	response.PriceResolution = calculationPriceReport(tasks, e.evidence, last)
	for i := range response.PriceResolution.APIPrices {
		check := &response.PriceResolution.APIPrices[i]
		annotateAPIFreshness(check, e.prices.now())
		if check.FreshnessStatus == "expired" || check.FreshnessStatus == "invalid" {
			check.Status, check.Reason = "unavailable", "api_quote_expired_restart_prepare"
		}
	}
	for i := range response.PriceResolution.EMARoutes {
		check := &response.PriceResolution.EMARoutes[i]
		if check.Status == "available" && check.ValidUntil != nil && !e.prices.onchainTime().Before(*check.ValidUntil) {
			check.Status, check.Reason, check.USD = "unavailable", "ema_quote_expired_restart_prepare", nil
		}
	}
	e.tasks, e.history, e.historyAttempts = tasks, history, attempts
	e.evidence = response.PriceResolution
	e.boldPrice, e.boldPriceAttempts = boldPrice, boldPriceAttempts
	return e.response(id, "valued", response, last, s.calculations.now())
}

func invalidateCalculationQuotes(ctx context.Context, p *stakeDAOPrices, chainID int64, tasks []dto.StakeDAOCalculationTask) {
	for i := range tasks {
		if tasks[i].Status != "available" {
			continue
		}
		if _, err := p.GetTokenQuote(ctx, tasks[i].Token, chainID); err == nil {
			continue
		}
		reason, refreshable := p.calculationQuoteFailure(ctx, prices.TokenKey{ChainID: chainID, Address: tasks[i].Token})
		tasks[i].Status, tasks[i].Reason = "unavailable", reason
		if refreshable && tasks[i].Attempts < calculationMaxAttempts {
			tasks[i].Status = "retryable"
		}
	}
}

func calculationPriceReport(tasks []dto.StakeDAOCalculationTask, previous, last *dto.StakeDAOPriceResolution) *dto.StakeDAOPriceResolution {
	r := &dto.StakeDAOPriceResolution{Status: "available", Requested: len(tasks)}
	for _, task := range tasks {
		r.Tokens = append(r.Tokens, task.Resolution)
		if task.Status == "available" {
			r.Available++
		}
	}
	if r.Available < r.Requested {
		r.Status, r.Reason = "partial", "price_unavailable_or_pending"
	}
	if last != nil {
		r.BudgetSeconds, r.ElapsedMilliseconds = last.BudgetSeconds, last.ElapsedMilliseconds
	}
	for _, report := range []*dto.StakeDAOPriceResolution{previous, last} {
		if report == nil {
			continue
		}
		for _, check := range report.EMARoutes {
			found := false
			for i := range r.EMARoutes {
				if r.EMARoutes[i].Token == check.Token {
					r.EMARoutes[i], found = check, true
					break
				}
			}
			if !found {
				r.EMARoutes = append(r.EMARoutes, check)
			}
		}
		for _, check := range report.APIPrices {
			found := false
			for i := range r.APIPrices {
				if r.APIPrices[i].Token == check.Token && r.APIPrices[i].Source == check.Source {
					r.APIPrices[i], found = check, true
					break
				}
			}
			if !found {
				r.APIPrices = append(r.APIPrices, check)
			}
		}
	}
	return r
}

func (e *calculation) response(id, stage string, data *dto.StakeDAOPoolsResponse, last *dto.StakeDAOPriceResolution, now time.Time) (*dto.StakeDAOCalculationResponse, error) {
	p := dto.StakeDAOCalculationProgress{TotalPrices: len(e.tasks)}
	for _, t := range e.tasks {
		switch t.Status {
		case "available":
			p.AvailablePrices++
		case "unavailable":
			p.UnavailablePrices++
		case "retryable":
			p.RetryablePrices++
		default:
			p.PendingPrices++
		}
	}
	for i, pool := range data.Pools {
		if pool.Yield != nil {
			if _, done := e.history[i]; !done {
				p.PendingHistory++
			}
		}
	}
	status := "partial"
	if stage == "prepared" {
		status = "ready_for_prices"
	} else if p.PendingPrices+p.RetryablePrices+p.PendingHistory == 0 {
		status = "complete"
		if p.UnavailablePrices > 0 {
			status = "complete_with_unavailable_prices"
		}
	}
	r := &dto.StakeDAOCalculationResponse{StakeDAOPoolsResponse: *data, CalculationID: id, Stage: stage, Status: status,
		Storage: "memory", CreatedAt: e.created, ExpiresAt: e.expires, Progress: p,
		PriceTasks: append([]dto.StakeDAOCalculationTask(nil), e.tasks...), LastStep: last}
	// Detached public data: neither a caller nor Echo serialization can mutate
	// raw state, nested history slices or quote task state held for the next step.
	encoded, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var copy dto.StakeDAOCalculationResponse
	if err := json.Unmarshal(encoded, &copy); err != nil {
		return nil, err
	}
	e.addCalculationFreshness(&copy, now)
	return &copy, nil
}

func boundedCalculationClone(raw *dto.StakeDAOPoolsResponse) (*dto.StakeDAOPoolsResponse, error) {
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	if len(data) > calculationMaxBytes {
		return nil, ErrCalculationCapacity
	}
	var out dto.StakeDAOPoolsResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	// These internal completeness flags intentionally are not part of JSON.
	for i := range out.Pools {
		out.Pools[i].RewardsComplete = raw.Pools[i].RewardsComplete
		out.Pools[i].VaultExtrasComplete = raw.Pools[i].VaultExtrasComplete
	}
	return &out, nil
}

func calculationPoolTokens(p dto.StakeDAOPool) []common.Address {
	if p.AssetAmount == nil {
		return nil
	}
	amount, err := decimal.NewFromString(*p.AssetAmount)
	if err != nil || !amount.IsPositive() {
		return nil
	}
	tokens := []common.Address{p.AssetAddress}
	positive := func(token common.Address, rate *string) {
		if rate != nil {
			if n, err := decimal.NewFromString(*rate); err == nil && n.IsPositive() {
				tokens = append(tokens, token)
			}
		}
	}
	for _, r := range p.Rewards {
		positive(r.Token, r.RatePerSecond)
	}
	if p.Yield != nil {
		for _, r := range p.Yield.GaugeExtra.Rewards {
			positive(r.Token, r.RatePerSecond)
		}
	}
	return tokens
}

func calculationTokens(pools []dto.StakeDAOPool) []common.Address {
	counts := make(map[common.Address]int)
	var tokens []common.Address
	for _, p := range pools {
		for _, token := range calculationPoolTokens(p) {
			if token == (common.Address{}) {
				continue
			}
			if counts[token] == 0 {
				tokens = append(tokens, token)
			}
			counts[token]++
		}
	}
	priority := func(token common.Address) int {
		if token == common.HexToAddress("0xd533a949740bb3306d119cc777fa900ba034cd52") {
			return 2
		}
		if token == boldYieldAsset || token == weETHFeePool || token == common.HexToAddress("0x971add32ea87f10bd192671630be3be8a11b8623") {
			return 1
		}
		return 0
	}
	sort.SliceStable(tokens, func(i, j int) bool {
		if a, b := priority(tokens[i]), priority(tokens[j]); a != b {
			return a > b
		}
		return counts[tokens[i]] > counts[tokens[j]]
	})
	return tokens
}

func calculationRetryable(r prices.Resolution) bool {
	return r.Status == "interrupted" || r.Reason == "rpc_transport_error" || r.Reason == "rpc_error" || r.Reason == "rpc_http_error" && (r.HTTPStatus == 429 || r.HTTPStatus >= 500) || strings.Contains(r.Reason, "deadline_exceeded")
}

func verifyCalculationHeader(ctx context.Context, client stakeDAORPC, expected *types.Header) error {
	if expected == nil || expected.Number == nil || expected.Number.Sign() <= 0 || expected.Time == 0 {
		return ErrCalculationSnapshot
	}
	h, err := client.HeaderByNumber(ctx, expected.Number)
	if err != nil {
		return fmt.Errorf("%w: calculation header: %w", ErrRPCUnavailable, err)
	}
	if h == nil || h.Number == nil || h.Number.Cmp(expected.Number) != 0 || h.Hash() != expected.Hash() {
		return ErrCalculationSnapshot
	}
	return nil
}

// Local to the new path: do not change another platform's shared HTTP client.
type calculationRPC struct {
	stakeDAORPC
	timeout time.Duration
}

func (c *calculationRPC) ChainID(ctx context.Context) (*big.Int, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.stakeDAORPC.ChainID(ctx)
}
func (c *calculationRPC) BlockNumber(ctx context.Context) (uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.stakeDAORPC.BlockNumber(ctx)
}
func (c *calculationRPC) HeaderByNumber(ctx context.Context, block *big.Int) (*types.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.stakeDAORPC.HeaderByNumber(ctx, block)
}
func (c *calculationRPC) CodeAt(ctx context.Context, address common.Address, block *big.Int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.stakeDAORPC.CodeAt(ctx, address, block)
}
func (c *calculationRPC) FilterLogs(ctx context.Context, query ethereum.FilterQuery) ([]types.Log, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.stakeDAORPC.FilterLogs(ctx, query)
}
func (c *calculationRPC) CallContract(ctx context.Context, call ethereum.CallMsg, block *big.Int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.stakeDAORPC.CallContract(ctx, call, block)
}
