package stakedao

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ABIevm/internal/rpcclient"
	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"
)

var (
	ErrUnsupportedNetwork     = errors.New("unsupported StakeDAO network")
	ErrRPCUnavailable         = errors.New("StakeDAO RPC unavailable")
	ErrInvalidDiagnosticBlock = errors.New("diagnostic block is beyond the current head")
)

const vaultRegisteredABI = `[{"anonymous":false,"inputs":[{"indexed":true,"name":"gauge","type":"address"},{"indexed":true,"name":"vault","type":"address"},{"indexed":true,"name":"asset","type":"address"},{"indexed":false,"name":"rewardReceiver","type":"address"},{"indexed":false,"name":"protocolId","type":"bytes4"}],"name":"VaultRegistered","type":"event"}]`

type stakeDAORPC interface {
	ChainID(context.Context) (*big.Int, error)
	BlockNumber(context.Context) (uint64, error)
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	CodeAt(context.Context, common.Address, *big.Int) ([]byte, error)
	FilterLogs(context.Context, ethereum.FilterQuery) ([]types.Log, error)
	CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error)
	Close()
}

type stakeDAONetwork struct {
	rpcURL          string
	logsRPCURL      string
	chainID         int64
	controller      common.Address
	deploymentBlock uint64
}

// StakeDAOService owns its RPC client; concurrent HTTP requests use separate instances.
type StakeDAOService struct {
	calculations    *calculationCache
	preparation     *CalculationOptions // request-local; nil preserves the ordinary endpoint
	registry        *RegistryService
	boldYield       BOLDYieldReader
	client          stakeDAORPC
	controller      common.Address
	chainID         int64
	prices          prices.Provider
	snapshotTime    uint64
	deploymentBlock uint64
	configErr       error
	diagnostics     bool
	batches         *snapshotBatcher
	trading         *TradingHistoryService
	feeLogsRPCURL   string
	networks        map[string]stakeDAONetwork
	dial            func(context.Context, string) (stakeDAORPC, error)
}

func NewStakeDAOService(priceService prices.Provider) *StakeDAOService {
	rpcURL := os.Getenv("STAKEDAO_ETHEREUM_RPC_URL")
	if rpcURL == "" {
		rpcURL = "https://eth.llamarpc.com"
	}
	deploymentBlock := uint64(23225415)
	var configErr error
	if text := os.Getenv("STAKEDAO_CONTROLLER_DEPLOYMENT_BLOCK"); text != "" {
		var err error
		deploymentBlock, err = strconv.ParseUint(text, 10, 64)
		if err != nil || deploymentBlock == 0 {
			configErr = errors.New("STAKEDAO_CONTROLLER_DEPLOYMENT_BLOCK must be a positive decimal block number")
		}
	}
	if priceService != nil {
		priceService = newStakeDAOPrices(priceService)
	}
	return &StakeDAOService{
		calculations: newCalculationCache(),
		prices:       priceService,
		trading:      newTradingHistoryService(),
		configErr:    configErr,
		networks: map[string]stakeDAONetwork{
			"ethereum": {rpcURL: rpcURL, logsRPCURL: strings.TrimSpace(os.Getenv("STAKEDAO_ETHEREUM_LOGS_RPC_URL")), chainID: 1, controller: common.HexToAddress(PROTOCOL_CONTROLLER_ETH_ARB), deploymentBlock: deploymentBlock},
		},
		dial: func(ctx context.Context, endpoint string) (stakeDAORPC, error) {
			return rpcclient.DialContext(ctx, endpoint)
		},
	}
}

// NewStakeDAOServiceWithRegistry uses persistent discovery for full requests.
// Bounded manual samples keep their existing direct Controller path.
func NewStakeDAOServiceWithRegistry(priceService prices.Provider, store RegistryStore) *StakeDAOService {
	s := NewStakeDAOService(priceService)
	if store != nil {
		s.registry = NewRegistryService(store)
		if estimates, ok := store.(FeeEstimateStore); ok {
			s.trading.estimates = estimates
		}
	}
	return s
}

// WithBOLDYieldReader configures the read-only enrichment before serving requests.
// Request workers share this reader, not the automation's mutable RPC state.
func (s *StakeDAOService) WithBOLDYieldReader(reader BOLDYieldReader) *StakeDAOService {
	s.boldYield = reader
	return s
}

// GetPools synchronizes persistent discovery when configured; token prices are shared across requests.
func (s *StakeDAOService) GetPools(ctx context.Context, network string) (*dto.StakeDAOPoolsResponse, error) {
	return s.getPoolsWithSelection(ctx, network, nil)
}

func (s *StakeDAOService) getPoolsWithSelection(ctx context.Context, network string, sample *poolSample) (result *dto.StakeDAOPoolsResponse, err error) {
	return s.getPoolsWithMode(ctx, network, sample, nil)
}

func (s *StakeDAOService) getPoolsWithMode(ctx context.Context, network string, sample *poolSample, preparation *CalculationOptions) (result *dto.StakeDAOPoolsResponse, err error) {
	config, ok := s.networks[network]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedNetwork, network)
	}
	if sample == nil && s.configErr != nil {
		return nil, s.configErr
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	progress := newLoadProgress(slog.Default(), network, sample != nil)
	ctx = context.WithValue(ctx, progressContextKey{}, progress)
	finish := progress.watch(ctx, 15*time.Second)
	defer func() { finish(err) }()
	progress.setStage("dial")
	client, err := s.dial(ctx, config.rpcURL)
	if err != nil {
		return nil, fmt.Errorf("%w: dial: %w", ErrRPCUnavailable, err)
	}
	defer client.Close()
	if preparation != nil {
		client = &calculationRPC{stakeDAORPC: client, timeout: calculationRPCTimeout}
	}
	client = &observedRPC{stakeDAORPC: client, progress: progress}
	if sample != nil {
		client = newSampleRPC(client)
	}
	progress.setStage("chain_id")
	chainID, err := client.ChainID(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: chain ID: %w", ErrRPCUnavailable, err)
	}
	if chainID == nil || chainID.Cmp(big.NewInt(config.chainID)) != 0 {
		return nil, fmt.Errorf("%w: expected chain ID %d", ErrRPCUnavailable, config.chainID)
	}
	worker := &StakeDAOService{registry: s.registry, boldYield: s.boldYield, client: client, controller: config.controller, chainID: config.chainID, prices: s.prices, deploymentBlock: config.deploymentBlock, trading: s.trading, feeLogsRPCURL: config.logsRPCURL, dial: s.dial}
	worker.preparation = preparation
	worker.diagnostics = sample != nil && sample.diagnostics
	return worker.getPoolsSelected(ctx, network, sample)
}

func (s *StakeDAOService) getPools(ctx context.Context, network string) (*dto.StakeDAOPoolsResponse, error) {
	return s.getPoolsSelected(ctx, network, nil)
}

func (s *StakeDAOService) getPoolsSelected(ctx context.Context, network string, sample *poolSample) (*dto.StakeDAOPoolsResponse, error) {
	progress := progressFrom(ctx)
	progress.setStage("snapshot")
	toBlock, err := s.client.BlockNumber(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: latest block: %w", ErrRPCUnavailable, err)
	}
	requestedBlock := uint64(0)
	if sample != nil {
		requestedBlock = sample.blockNumber
	}
	if s.preparation != nil {
		requestedBlock = s.preparation.BlockNumber
	}
	if requestedBlock != 0 {
		if requestedBlock > toBlock {
			return nil, ErrInvalidDiagnosticBlock
		}
		toBlock = requestedBlock
	}
	progress.blockSelection(requestedBlock, toBlock)
	block := new(big.Int).SetUint64(toBlock)
	header, err := s.client.HeaderByNumber(ctx, block)
	if err != nil {
		return nil, fmt.Errorf("%w: snapshot header: %w", ErrRPCUnavailable, err)
	}
	if header == nil || header.Number == nil || header.Number.Cmp(block) != 0 {
		return nil, errors.New("invalid StakeDAO snapshot header")
	}
	s.snapshotTime = header.Time
	if sample != nil && sample.stateOnly {
		return s.stateSnapshot(ctx, network, block, header, sample.gauges)
	}
	if sample != nil && sample.strictPrices {
		s.prices = newStakeDAOSnapshotPrices(header.Time)
	}
	var vaults []StakeDAOVaultInfo
	if sample != nil && len(sample.gauges) > 0 {
		progress.setStage("gauge_registrations")
		vaults, err = s.currentGaugeRegistrations(ctx, block, sample.gauges)
	} else {
		var fromBlock, logsToBlock uint64
		if sample == nil {
			fromBlock, err = s.controllerStartBlock(toBlock)
			logsToBlock = toBlock
			if err != nil {
				return nil, err
			}
		} else {
			if sample.toBlock > toBlock {
				return nil, errors.New("sample log range extends beyond the current block")
			}
			fromBlock, logsToBlock = sample.fromBlock, sample.toBlock
		}
		var registryClient registryChainReader = s.client
		if sample == nil && s.feeLogsRPCURL != "" {
			progress.setStage("registry_logs_rpc")
			var closeLogs func()
			registryClient, closeLogs, err = s.openRegistryLogSource(ctx, header)
			if err != nil {
				return nil, err
			}
			defer closeLogs()
		}
		if sample == nil && s.registry != nil {
			progress.setStage("registry_sync")
			vaults, err = s.registry.SyncAndList(ctx, registryClient, RegistryKey{ChainID: s.chainID, Platform: "stakedao", Controller: s.controller}, fromBlock, toBlock)
		} else {
			progress.setStage("discovery")
			vaults, err = DiscoverStakeDAOVaults(ctx, registryClient, s.controller, fromBlock, logsToBlock)
		}
		if err == nil && sample == nil && s.feeLogsRPCURL != "" {
			// Check the unfinalized tail too before using its registrations.
			var verified *types.Header
			verified, err = registryClient.HeaderByNumber(ctx, block)
			if err == nil && verified.Hash() != header.Hash() {
				err = fmt.Errorf("%w: registry logs snapshot changed", ErrRPCUnavailable)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	response := &dto.StakeDAOPoolsResponse{
		Network: network, BlockNumber: toBlock,
		Pools: make([]dto.StakeDAOPool, 0, len(vaults)),
	}
	if requestedBlock != 0 {
		response.RequestedBlockNumber = &requestedBlock
	}
	response.Pools, response.Errors, response.PoolReads, err = s.loadPoolsAt(ctx, block, vaults, sample)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sample != nil && len(response.Pools) == 0 {
		if len(sample.gauges) > 0 {
			return nil, errors.New("no active vaults for the requested gauges in current Controller state; check the gauge addresses")
		}
		return nil, errors.New("no current matching vault registrations in the sample window; choose another window of up to 100 blocks")
	}
	if s.preparation != nil {
		return s.finishCalculationPreparation(ctx, response, header)
	}
	tokens := make([]common.Address, 0, len(response.Pools)*2)
	for _, pool := range response.Pools {
		// A known zero amount has zero TVL without a quote. Unknown/invalid
		// amounts cannot be valued either, so their prices won't enable APR.
		if pool.AssetAmount == nil {
			continue
		}
		amount, err := decimal.NewFromString(*pool.AssetAmount)
		if err != nil || !amount.IsPositive() {
			continue
		}
		tokens = append(tokens, pool.AssetAddress)
		for _, reward := range pool.Rewards {
			if reward.RatePerSecond != nil {
				rate, err := decimal.NewFromString(*reward.RatePerSecond)
				if err == nil && rate.IsPositive() {
					tokens = append(tokens, reward.Token)
				}
			}
		}
		if pool.Yield != nil {
			for _, reward := range pool.Yield.GaugeExtra.Rewards {
				if reward.RatePerSecond != nil {
					rate, err := decimal.NewFromString(*reward.RatePerSecond)
					if err == nil && rate.IsPositive() {
						tokens = append(tokens, reward.Token)
					}
				}
			}
		}
	}
	priceWorkers := 0
	if s.prices != nil {
		priceWorkers = 1
		if _, ok := s.prices.(prices.SnapshotProvider); ok && sample == nil {
			priceWorkers = stakeDAOPriceWorkers
		}
	}
	progress.pricesStarted(priceWorkers)
	response.PriceResolution, err = s.resolvePoolPrices(ctx, toBlock, tokens, priceWorkers, sample == nil)
	if err != nil {
		return nil, err
	}
	progress.setStage("valuation")
	for i := range response.Pools {
		response.Errors = append(response.Errors, s.valuePool(ctx, &response.Pools[i])...)
		response.Errors = append(response.Errors, s.valueRewards(ctx, &response.Pools[i])...)
		setAPRReasons(&response.Pools[i], response.Errors)
		s.valueYieldBreakdown(ctx, &response.Pools[i])
		s.addBOLDHistoricalYield(ctx, toBlock, &response.Pools[i])
		if s.diagnostics {
			s.addPoolDiagnostics(ctx, block, &response.Pools[i])
			s.addBoldRewardRoute(ctx, block, &response.Pools[i])
			if sample != nil && sample.strictPrices {
				addReaderModel(block.Uint64(), &response.Pools[i])
			}
		}
	}
	progress.setStage("trading_history")
	if sample == nil {
		historyCtx, cancelHistory, _ := loadStageContext(ctx, 45*time.Second, 5*time.Second)
		s.addTradingHistory(historyCtx, header, response.Pools)
		cancelHistory()
	} else {
		s.addTradingHistory(ctx, header, response.Pools)
	}
	if sample != nil && sample.weETHFeeDays != 0 {
		progress.setStage("weeth_fee_estimate")
		for i := range response.Pools {
			s.addWeETHFeeEstimate(ctx, header, sample.weETHFeeDays, &response.Pools[i])
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if client, ok := s.client.(*sampleRPC); ok && client.exhausted {
		return nil, errors.New("sample RPC request budget exhausted; retry with -limit 1")
	}
	progress.setStage("verify_snapshot")
	finalHeader, err := s.client.HeaderByNumber(ctx, block)
	if err != nil {
		return nil, fmt.Errorf("%w: verify snapshot: %w", ErrRPCUnavailable, err)
	}
	if finalHeader == nil || finalHeader.Hash() != header.Hash() {
		return nil, errors.New("StakeDAO snapshot block was reorganized; retry the request")
	}
	if s.diagnostics {
		response.BlockTimestamp = s.snapshotTime
		hash := header.Hash()
		response.BlockHash = &hash
		response.StrictPrices = sample != nil && sample.strictPrices
		if client, ok := s.client.(*sampleRPC); ok {
			response.RPCAttempts = 300 - client.remaining
		}
	}
	return response, nil
}

// The original live Alchemy binary search located first code at 23225415
// (reported in the user's subsequent eth_getLogs failure). Reuse that start
// instead of requiring archive state on every request. A creation receipt was
// not independently retrieved in this environment; provenance is in README.md.
func (s *StakeDAOService) controllerStartBlock(toBlock uint64) (uint64, error) {
	if s.deploymentBlock == 0 || s.deploymentBlock > toBlock {
		return 0, errors.New("Controller deployment block is unknown or beyond the snapshot")
	}
	return s.deploymentBlock, nil
}

type StakeDAOVaultInfo struct {
	Gauge          common.Address
	Vault          common.Address
	Asset          common.Address
	RewardReceiver common.Address
	ProtocolID     [4]byte
}

type vaultLogReader interface {
	FilterLogs(context.Context, ethereum.FilterQuery) ([]types.Log, error)
}

// DiscoverStakeDAOVaults reads a bounded history, keeping the latest registration per gauge.
func DiscoverStakeDAOVaults(ctx context.Context, client vaultLogReader, controller common.Address, fromBlock, toBlock uint64) ([]StakeDAOVaultInfo, error) {
	if fromBlock > toBlock {
		return nil, errors.New("invalid StakeDAO discovery block range")
	}
	parsed, err := abi.JSON(strings.NewReader(vaultRegisteredABI))
	if err != nil {
		return nil, err
	}
	event := parsed.Events["VaultRegistered"]
	logs, err := readRegistrationLogs(ctx, client, controller, event.ID, fromBlock, toBlock)
	if err != nil {
		return nil, err
	}
	sort.Slice(logs, func(i, j int) bool {
		if logs[i].BlockNumber != logs[j].BlockNumber {
			return logs[i].BlockNumber < logs[j].BlockNumber
		}
		if logs[i].TxIndex != logs[j].TxIndex {
			return logs[i].TxIndex < logs[j].TxIndex
		}
		return logs[i].Index < logs[j].Index
	})
	registrations := make(map[common.Address]StakeDAOVaultInfo)
	for _, entry := range logs {
		if entry.Removed {
			continue
		}
		if entry.Address != controller || entry.BlockNumber < fromBlock || entry.BlockNumber > toBlock || len(entry.Topics) != 4 || entry.Topics[0] != event.ID {
			return nil, fmt.Errorf("invalid VaultRegistered log at block %d", entry.BlockNumber)
		}
		info, err := decodeVaultRegistration(parsed, entry)
		if err != nil {
			return nil, err
		}
		registrations[info.Gauge] = info
	}
	result := make([]StakeDAOVaultInfo, 0, len(registrations))
	for _, info := range registrations {
		result = append(result, info)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Gauge.Hex() < result[j].Gauge.Hex() })
	return result, nil
}

func decodeVaultRegistration(parsed abi.ABI, entry types.Log) (StakeDAOVaultInfo, error) {
	if len(entry.Topics) != 4 || entry.Topics[0] != parsed.Events["VaultRegistered"].ID {
		return StakeDAOVaultInfo{}, errors.New("invalid VaultRegistered topics")
	}
	var decoded struct {
		RewardReceiver common.Address
		ProtocolId     [4]byte
	}
	if err := parsed.UnpackIntoInterface(&decoded, "VaultRegistered", entry.Data); err != nil {
		return StakeDAOVaultInfo{}, fmt.Errorf("decode VaultRegistered at block %d: %w", entry.BlockNumber, err)
	}
	for _, topic := range entry.Topics[1:] {
		if new(big.Int).SetBytes(topic[:12]).Sign() != 0 {
			return StakeDAOVaultInfo{}, errors.New("invalid address padding in VaultRegistered")
		}
	}
	info := StakeDAOVaultInfo{Gauge: common.BytesToAddress(entry.Topics[1].Bytes()), Vault: common.BytesToAddress(entry.Topics[2].Bytes()), Asset: common.BytesToAddress(entry.Topics[3].Bytes()), RewardReceiver: decoded.RewardReceiver, ProtocolID: decoded.ProtocolId}
	if info.Gauge == (common.Address{}) || info.Vault == (common.Address{}) || info.Asset == (common.Address{}) {
		return StakeDAOVaultInfo{}, errors.New("zero gauge, vault or asset in VaultRegistered")
	}
	return info, nil
}

func (s *StakeDAOService) snapshotCall(ctx context.Context, block *big.Int, contract common.Address, abiJSON, method string, args ...interface{}) ([]interface{}, error) {
	if s.batches != nil {
		result := s.snapshotCalls(ctx, block, readContract(contract, abiJSON, method, args...))[0]
		return result.values, result.err
	}
	parsed, err := abi.JSON(strings.NewReader(abiJSON))
	if err != nil {
		return nil, err
	}
	data, err := parsed.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	raw, err := s.client.CallContract(ctx, ethereum.CallMsg{To: &contract, Data: data}, block)
	if err != nil {
		return nil, err
	}
	return parsed.Unpack(method, raw)
}

// More pool preparations fill batches without increasing simultaneous RPCs.
const stakeDAOPoolWorkers = 32
const stakeDAOPriceWorkers = 8

// Pool workers only produce request-local values. A single dispatcher groups
// their reads into Multicall; the shared RPC limiter still sees every batch.
func (s *StakeDAOService) loadPoolsAt(ctx context.Context, block *big.Int, vaults []StakeDAOVaultInfo, sample *poolSample) ([]dto.StakeDAOPool, []dto.StakeDAOPoolError, *dto.StakeDAOPoolReads, error) {
	return s.loadPoolsAtWithWorkers(ctx, block, vaults, sample, stakeDAOPoolWorkers)
}

func (s *StakeDAOService) loadPoolsAtWithWorkers(ctx context.Context, block *big.Int, vaults []StakeDAOVaultInfo, sample *poolSample, preparations int) ([]dto.StakeDAOPool, []dto.StakeDAOPoolError, *dto.StakeDAOPoolReads, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	loader := *s
	loader.batches = newSnapshotBatcher(ctx, s.client, block)
	started := time.Now()
	report := &dto.StakeDAOPoolReads{}
	defer func() {
		loader.batches.close()
		*report = loader.batches.report()
		report.ElapsedMilliseconds = time.Since(started).Milliseconds()
		if p := progressFrom(ctx); p != nil {
			p.logger.Info("StakeDAO pool reads", "event", "pool_reads_done", "stage", "pools", "pool_workers", report.Workers, "rpc_concurrency_limit", stakeDAOMulticallInFlight, "rpc_peak", report.PeakInFlight, "batches", report.Batches, "getters_sent", report.GettersSent, "average_batch_size", report.AverageBatchSize, "elapsed_ms", report.ElapsedMilliseconds)
		}
	}()
	progress := progressFrom(ctx)
	workers := min(max(1, preparations), stakeDAOPoolWorkers, len(vaults))
	if sample != nil {
		workers = min(1, len(vaults)) // Keep the manual sample's selection/budget sequential.
	}
	loader.batches.workers = workers
	progress.poolStarted(len(vaults), workers)
	pools := make([]dto.StakeDAOPool, 0, len(vaults))
	var issues []dto.StakeDAOPoolError
	if sample != nil {
		for index, info := range vaults {
			if len(pools) >= sample.limit {
				break
			}
			pool, errors, err := loader.loadPoolAt(ctx, info, block)
			if err != nil {
				return nil, nil, report, err
			}
			if pool != nil {
				pools = append(pools, *pool)
			}
			issues = append(issues, errors...)
			progress.poolProgress(index+1, len(pools), len(vaults), info.Gauge)
		}
		return pools, issues, report, ctx.Err()
	}
	type poolResult struct {
		index  int
		pool   *dto.StakeDAOPool
		issues []dto.StakeDAOPoolError
		err    error
	}
	jobs := make(chan int)
	results := make(chan poolResult, workers)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(jobs)
		for index := range vaults {
			select {
			case <-ctx.Done():
				return
			case jobs <- index:
			}
		}
	}()
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				if ctx.Err() != nil {
					return
				}
				pool, issues, err := loader.loadPoolAt(ctx, vaults[index], block)
				results <- poolResult{index: index, pool: pool, issues: issues, err: err}
				if err != nil {
					return
				}
			}
		}()
	}
	go func() { wg.Wait(); close(results) }()
	ordered := make([]poolResult, len(vaults))
	var firstErr error
	visited, loaded := 0, 0
	for result := range results {
		if result.err != nil {
			if firstErr == nil {
				firstErr = result.err
				cancel()
			}
			continue
		}
		ordered[result.index] = result
		visited++
		if result.pool != nil {
			loaded++
		}
		progress.poolProgress(visited, loaded, len(vaults), vaults[result.index].Gauge)
	}
	if err := loader.batches.err(); err != nil {
		return nil, nil, report, err
	}
	if firstErr != nil {
		return nil, nil, report, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, report, err
	}
	for _, result := range ordered {
		if result.pool != nil {
			pools = append(pools, *result.pool)
		}
		issues = append(issues, result.issues...)
	}
	return pools, issues, report, nil
}

func (s *StakeDAOService) loadPoolAt(ctx context.Context, info StakeDAOVaultInfo, block *big.Int) (*dto.StakeDAOPool, []dto.StakeDAOPoolError, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	current, err := s.currentGaugeRegistrations(ctx, block, []common.Address{info.Gauge})
	if err != nil {
		return nil, nil, err
	}
	if len(current) == 0 {
		return nil, nil, nil
	}
	state := current[0]
	if state.Vault != info.Vault || state.Asset != info.Asset || state.RewardReceiver != info.RewardReceiver || state.ProtocolID != info.ProtocolID {
		return nil, []dto.StakeDAOPoolError{poolIssue(info.Gauge, "registration", "Registration differs from Controller state at the snapshot block")}, nil
	}
	pool, issues := s.loadPool(ctx, info, block)
	s.loadPoolState(ctx, info, block, &pool)
	issues = append(issues, s.loadPoolRewardMechanism(ctx, info, block, &pool)...)
	issues = append(issues, s.loadRewardStreams(ctx, info, block, &pool)...)
	s.loadYieldBreakdown(ctx, info, block, &pool)
	if err := s.batches.err(); err != nil {
		return nil, nil, err
	}
	return &pool, issues, ctx.Err()
}

func (s *StakeDAOService) snapshotAddress(ctx context.Context, block *big.Int, contract common.Address, abiJSON, method string, args ...interface{}) (common.Address, error) {
	out, err := s.snapshotCall(ctx, block, contract, abiJSON, method, args...)
	return (snapshotResult{values: out, err: err}).address()
}

func (s *StakeDAOService) loadPool(ctx context.Context, info StakeDAOVaultInfo, block *big.Int) (dto.StakeDAOPool, []dto.StakeDAOPoolError) {
	pool := dto.StakeDAOPool{
		GaugeAddress: info.Gauge, VaultAddress: info.Vault, AssetAddress: info.Asset,
		RewardReceiver: info.RewardReceiver, ProtocolID: fmt.Sprintf("0x%x", info.ProtocolID),
		Source: "onchain", UpdatedAt: time.Now().UTC(),
		APRStatus: "unavailable",
		APRScope:  "vault_rewards",
		APYScope:  "trading_fees",
		Rewards:   make([]dto.StakeDAOReward, 0),
	}
	var issues []dto.StakeDAOPoolError
	data := s.snapshotCalls(ctx, block,
		readContract(info.Vault, erc20NameABI, "name"),
		readContract(info.Vault, erc20SymbolABI, "symbol"),
		readContract(info.Asset, erc20SymbolABI, "symbol"),
		readContract(info.Asset, erc20DecimalsABI, "decimals"),
		readContract(info.Vault, rewardVaultERC4626ABI, "totalAssets"),
	)
	readString := func(result snapshotResult, method, field string) string {
		out, err := result.values, result.err
		if err == nil && len(out) == 1 {
			if value, ok := out[0].(string); ok && strings.TrimSpace(value) != "" {
				return value
			}
		}
		issues = append(issues, poolIssue(info.Gauge, field, method+"() could not be read or decoded"))
		return ""
	}
	pool.Name = readString(data[0], "name", "name")
	pool.Symbol = readString(data[1], "symbol", "symbol")
	pool.AssetSymbol = readString(data[2], "symbol", "assetSymbol")
	pool.Name = nonEmpty(pool.Name, pool.Symbol, info.Gauge.Hex())
	decimalsOut, decimalsErr := data[3].values, data[3].err
	assetsOut, assetsErr := data[4].values, data[4].err
	var decimals uint8
	var decimalsOK bool
	if decimalsErr == nil && len(decimalsOut) == 1 {
		decimals, decimalsOK = decimalsOut[0].(uint8)
	}
	if !decimalsOK {
		issues = append(issues, poolIssue(info.Gauge, "assetDecimals", "decimals() could not be read or decoded"))
	} else {
		pool.AssetDecimals = &decimals
	}
	var assets *big.Int
	if assetsErr == nil && len(assetsOut) == 1 {
		assets, _ = assetsOut[0].(*big.Int)
	}
	if assets == nil {
		issues = append(issues, poolIssue(info.Gauge, "assetAmount", "totalAssets() could not be read or decoded"))
	} else if decimalsOK {
		divisor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
		amount := new(big.Rat).SetFrac(assets, divisor).FloatString(int(decimals))
		pool.AssetAmount = &amount
	}
	return pool, issues
}

func poolIssue(gauge common.Address, field, message string) dto.StakeDAOPoolError {
	return dto.StakeDAOPoolError{GaugeAddress: gauge, Field: field, Message: message}
}

func (s *StakeDAOService) valuePool(ctx context.Context, pool *dto.StakeDAOPool) []dto.StakeDAOPoolError {
	if pool.AssetAmount == nil {
		return []dto.StakeDAOPoolError{poolIssue(pool.GaugeAddress, "tvl", "Underlying asset amount is unavailable")}
	}
	amount, err := decimal.NewFromString(*pool.AssetAmount)
	if err != nil || amount.IsNegative() {
		return []dto.StakeDAOPoolError{poolIssue(pool.GaugeAddress, "tvl", "Invalid underlying asset amount")}
	}
	if amount.IsZero() {
		value := float64(0)
		pool.TVL = &value
		return nil
	}
	if s.prices == nil {
		issue := poolIssue(pool.GaugeAddress, "tvl", "Token price service is unavailable")
		issue.Code = "asset_price_missing"
		return []dto.StakeDAOPoolError{issue}
	}
	price, err := s.valuationPrice(ctx, pool, pool.AssetAddress)
	if err != nil {
		issue := poolIssue(pool.GaugeAddress, "tvl", "Fresh USD price for the underlying asset/LP token is unavailable")
		issue.Code = "asset_price_missing"
		return []dto.StakeDAOPoolError{issue}
	}
	if !price.IsPositive() {
		return []dto.StakeDAOPoolError{poolIssue(pool.GaugeAddress, "tvl", "Invalid asset amount or USD price")}
	}
	value, _ := amount.Mul(price).Float64()
	if math.IsInf(value, 0) || math.IsNaN(value) {
		return []dto.StakeDAOPoolError{poolIssue(pool.GaugeAddress, "tvl", "USD TVL cannot be represented")}
	}
	pool.TVL = &value
	pool.Source = "onchain+price-cache"
	return nil
}

// V2 primary rewards are accounted separately from RewardVault's extra reward streams.
// Getter signatures are confirmed by the published staking-v2 audits; no guessed reward_data ABI is used.
func (s *StakeDAOService) loadPoolRewardMechanism(ctx context.Context, info StakeDAOVaultInfo, block *big.Int, pool *dto.StakeDAOPool) []dto.StakeDAOPoolError {
	protocol := fmt.Sprintf("0x%x", info.ProtocolID)
	if protocol != "0xc715e373" && protocol != "0xb774acb8" {
		pool.RewardMechanism = "unsupported"
		issue := poolIssue(info.Gauge, "apr", "Unverified reward mechanism for this protocol ID")
		issue.Code = "unsupported_model"
		return []dto.StakeDAOPoolError{issue}
	}
	pool.RewardMechanism = "accountant"
	data := s.snapshotCalls(ctx, block,
		readContract(info.Vault, rewardVaultAccountantABI, "ACCOUNTANT"),
		readContract(s.controller, protocolControllerABI, "accountant", info.ProtocolID),
	)
	accountant, err := data[0].address()
	if err != nil || accountant == (common.Address{}) {
		return []dto.StakeDAOPoolError{poolIssue(info.Gauge, "apr", "RewardVault Accountant could not be read or decoded")}
	}
	pool.AccountantAddress = &accountant
	current, err := data[1].address()
	if err != nil || current != accountant {
		return []dto.StakeDAOPoolError{poolIssue(info.Gauge, "apr", "Vault Accountant does not match the current Controller Accountant")}
	}
	token, err := s.snapshotAddress(ctx, block, accountant, accountantRewardTokenABI, "REWARD_TOKEN")
	if err != nil || token == (common.Address{}) {
		return []dto.StakeDAOPoolError{poolIssue(info.Gauge, "apr", "Accountant reward token could not be read or decoded")}
	}
	pool.RewardToken = &token
	return nil
}

func (s *StakeDAOService) unsignedCall(ctx context.Context, block *big.Int, address common.Address, abiJSON, method string, args ...interface{}) (*big.Int, error) {
	out, err := s.snapshotCall(ctx, block, address, abiJSON, method, args...)
	return (snapshotResult{values: out, err: err}).unsigned()
}

func (s *StakeDAOService) addressList(ctx context.Context, block *big.Int, address common.Address, abiJSON, method string, args ...interface{}) ([]common.Address, error) {
	out, err := s.snapshotCall(ctx, block, address, abiJSON, method, args...)
	if err != nil {
		return nil, err
	}
	if len(out) != 1 {
		return nil, errors.New("invalid address list")
	}
	values, ok := out[0].([]common.Address)
	if !ok || len(values) > 16 {
		return nil, errors.New("unsupported address list")
	}
	return values, nil
}

func (s *StakeDAOService) loadRewardStreams(ctx context.Context, info StakeDAOVaultInfo, block *big.Int, pool *dto.StakeDAOPool) []dto.StakeDAOPoolError {
	if pool.RewardMechanism != "accountant" {
		return nil
	}
	var issues []dto.StakeDAOPoolError
	if pool.RewardToken != nil {
		rate, err := s.curvePrimaryRate(ctx, info, block, pool)
		if err != nil {
			issue := poolIssue(info.Gauge, "apr", "Primary reward-rate/fee/allocation data is unavailable or unsupported")
			var failure *primaryRewardError
			if errors.As(err, &failure) {
				issue = failure.issue
				issue.GaugeAddress = info.Gauge
			}
			issues = append(issues, issue)
		} else {
			value := rate.String()
			pool.Rewards = append(pool.Rewards, dto.StakeDAOReward{Token: *pool.RewardToken, Source: "curve-primary-net", RatePerSecond: &value})
		}
	}
	tokens, err := s.addressList(ctx, block, info.Vault, vaultV2ABI, "getRewardTokens")
	if err != nil {
		return append(issues, poolIssue(info.Gauge, "apr", "RewardVault extra reward list is unavailable"))
	}
	extraIssuesStart := len(issues)
	seen := map[common.Address]bool{}
	var reads []snapshotRead
	for _, token := range tokens {
		if token != (common.Address{}) && !seen[token] {
			reads = append(reads, readContract(info.Vault, vaultV2ABI, "rewardData", token), readContract(token, erc20DecimalsABI, "decimals"))
			seen[token] = true
		}
	}
	extra := s.snapshotCalls(ctx, block, reads...)
	clear(seen)
	index := 0
	for _, token := range tokens {
		if token == (common.Address{}) || seen[token] {
			issues = append(issues, poolIssue(info.Gauge, "apr", "Invalid or duplicate extra reward token"))
			continue
		}
		seen[token] = true
		reward := dto.StakeDAOReward{Token: token, Source: "vault-extra", DistributionStatus: "unavailable"}
		out, err := extra[index].values, extra[index].err
		decimals, decErr := extra[index+1].unsigned()
		index += 2
		if err == nil && len(out) == 5 {
			finish, okFinish := out[2].(uint32)
			raw, okRate := out[3].(*big.Int)
			distributor, okDistributor := out[0].(common.Address)
			if okFinish && okRate && raw != nil && raw.Sign() >= 0 && okDistributor && distributor != (common.Address{}) {
				period := uint64(finish)
				reward.PeriodFinish = &period
				value := "0"
				switch {
				case period == 0 && raw.Sign() == 0:
					reward.DistributionStatus = "not_started"
					reward.RatePerSecond = &value
				case period <= s.snapshotTime:
					reward.DistributionStatus = "expired"
					reward.RatePerSecond = &value
				case raw.Sign() == 0:
					reward.DistributionStatus = "zero_rate"
					reward.RatePerSecond = &value
				case decErr == nil && decimals.IsUint64() && decimals.Uint64() <= 255:
					// Verified RewardVault rate is scaled by 1e18 in addition to ERC20 decimals.
					value = decimal.NewFromBigInt(raw, -18-int32(decimals.Uint64())).String()
					reward.DistributionStatus = "active"
					reward.RatePerSecond = &value
				}
			}
		}
		if reward.RatePerSecond == nil {
			issues = append(issues, poolIssue(info.Gauge, "apr", "Extra reward rate or decimals could not be read"))
		}
		pool.Rewards = append(pool.Rewards, reward)
	}
	pool.VaultExtrasComplete = len(issues) == extraIssuesStart
	pool.RewardsComplete = len(issues) == 0 && pool.RewardToken != nil
	return issues
}

// primaryRewardError keeps the original error for cancellation checks, but only
// exposes a controlled reason and onchain call location in JSON. RPC errors can
// contain credential-bearing URLs and must never be copied into Message.
type primaryRewardError struct {
	issue dto.StakeDAOPoolError
	cause error
}

func (e *primaryRewardError) Error() string { return e.issue.Message }
func (e *primaryRewardError) Unwrap() error { return e.cause }

// Snapshot projection of Curve emissions, after Accountant fees. Convex primary
// CRV is fee-exempt from the protocol fee; CHECKPOINT harvest fees apply to both targets.
func (s *StakeDAOService) curvePrimaryRate(ctx context.Context, info StakeDAOVaultInfo, block *big.Int, pool *dto.StakeDAOPool) (rate decimal.Decimal, err error) {
	issue := dto.StakeDAOPoolError{Field: "apr"}
	step := func(stage string, contract common.Address, method, message string) {
		issue.Stage, issue.Method, issue.Message = stage, method, message
		issue.Code = "primary_reward_" + stage
		issue.Contract = nil
		if contract != (common.Address{}) {
			address := contract
			issue.Contract = &address
		}
	}
	defer func() {
		if err != nil {
			err = &primaryRewardError{issue: issue, cause: err}
		}
	}()
	step("model", info.Vault, "", "Primary reward model is unsupported for this chain or protocol")
	if s.chainID != 1 || info.ProtocolID != [4]byte{0xc7, 0x15, 0xe3, 0x73} || pool.AccountantAddress == nil || pool.RewardToken == nil {
		return decimal.Zero, errors.New("unsupported primary model")
	}
	step("strategy", info.Vault, "strategy", "Vault strategy could not be read or is zero")
	strategy, err := s.snapshotAddress(ctx, block, info.Vault, vaultV2ABI, "strategy")
	if err != nil || strategy == (common.Address{}) {
		return decimal.Zero, errors.New("strategy unavailable")
	}
	data := s.snapshotCalls(ctx, block,
		readContract(strategy, strategyV2ABI, "ACCOUNTANT"),
		readContract(strategy, strategyV2ABI, "balanceOf", info.Gauge),
		readContract(strategy, strategyV2ABI, "REWARD_TOKEN"),
		readContract(strategy, strategyV2ABI, "LOCKER"),
		readContract(info.Vault, vaultV2ABI, "allocator"),
		readContract(*pool.AccountantAddress, accountantV2ABI, "getProtocolFeePercent"),
		readContract(*pool.AccountantAddress, accountantV2ABI, "getHarvestFeePercent"),
		readContract(info.Vault, vaultV2ABI, "POLICY"),
		readContract(*pool.RewardToken, erc20DecimalsABI, "decimals"),
		readContract(*pool.AccountantAddress, accountantV2ABI, "totalSupply", info.Vault),
	)
	step("strategy_accountant", strategy, "ACCOUNTANT", "Strategy Accountant could not be read or differs from the vault Accountant")
	strategyAccountant, err := data[0].address()
	if err != nil || strategyAccountant != *pool.AccountantAddress {
		return decimal.Zero, errors.New("strategy Accountant mismatch")
	}
	step("physical_allocation", strategy, "balanceOf", "Strategy physical allocation or vault asset amount is unavailable")
	physical, err := data[1].unsigned()
	if err != nil || pool.AssetAmount == nil || pool.AssetDecimals == nil {
		return decimal.Zero, errors.New("physical allocation unavailable")
	}
	step("accounting_match", info.Vault, "totalAssets", "Vault assets are invalid or differ from Accountant supply")
	assets, err := decimal.NewFromString(*pool.AssetAmount)
	if err != nil || assets.IsNegative() {
		return decimal.Zero, errors.New("invalid vault assets")
	}
	units := assets.Shift(int32(*pool.AssetDecimals))
	accounted := units.BigInt()
	if !units.Equal(decimal.NewFromBigInt(accounted, 0)) {
		return decimal.Zero, errors.New("vault assets are not an integral LP quantity")
	}
	step("accountant_supply", *pool.AccountantAddress, "totalSupply", "Accountant vault supply could not be read or decoded")
	supply, err := data[9].unsigned()
	if err != nil {
		return decimal.Zero, err
	}
	step("accounting_match", *pool.AccountantAddress, "totalSupply", "Vault assets differ from Accountant vault supply")
	if supply.Cmp(accounted) != 0 {
		return decimal.Zero, errors.New("vault assets differ from Accountant supply")
	}
	physicalAmount := decimal.NewFromBigInt(physical, -int32(*pool.AssetDecimals))
	surplus := decimal.Max(physicalAmount.Sub(assets), decimal.Zero)
	pool.Allocation = &dto.StakeDAOAllocation{
		AccountedAssets: assets.StringFixed(int32(*pool.AssetDecimals)),
		PhysicalAssets:  physicalAmount.StringFixed(int32(*pool.AssetDecimals)),
		SurplusAssets:   surplus.StringFixed(int32(*pool.AssetDecimals)),
		Status:          "covered",
	}
	step("allocation_coverage", strategy, "balanceOf", "Strategy physical LP balance does not cover accounted vault assets")
	if physical.Cmp(accounted) < 0 {
		pool.Allocation.Status = "deficit"
		return decimal.Zero, errors.New("physical LP deficit")
	}
	if physical.Cmp(accounted) > 0 {
		step("allocation_model", strategy, "", "Surplus reward distribution is unverified for this Strategy/Accountant")
		pool.Allocation.Status = "unverified"
		if strategy != common.HexToAddress(curveSurplusStrategyEthereum) || *pool.AccountantAddress != common.HexToAddress(curveSurplusAccountantEthereum) {
			return decimal.Zero, errors.New("unsupported surplus reward model")
		}
		pool.Allocation.Status = "surplus"
	}
	step("strategy_reward_token", strategy, "REWARD_TOKEN", "Strategy reward token could not be read or differs from Accountant reward token")
	strategyToken, err := data[2].address()
	if err != nil || strategyToken != *pool.RewardToken {
		return decimal.Zero, errors.New("strategy reward token mismatch")
	}
	step("locker", strategy, "LOCKER", "Strategy Locker could not be read or is zero")
	locker, err := data[3].address()
	if err != nil || locker == (common.Address{}) {
		return decimal.Zero, errors.New("locker unavailable")
	}
	step("allocator", info.Vault, "allocator", "Vault allocator could not be read")
	allocator, err := data[4].address()
	if err != nil {
		return decimal.Zero, err
	}
	step("allocation_targets", allocator, "getAllocationTargets", "Allocation targets could not be read or decoded")
	targets, err := s.addressList(ctx, block, allocator, allocatorV2ABI, "getAllocationTargets", info.Gauge)
	if err != nil {
		return decimal.Zero, err
	}
	step("protocol_fee", *pool.AccountantAddress, "getProtocolFeePercent", "Accountant protocol fee could not be read")
	protocolFee, err := data[5].unsigned()
	if err != nil {
		return decimal.Zero, err
	}
	step("harvest_fee", *pool.AccountantAddress, "getHarvestFeePercent", "Accountant harvest fee could not be read")
	harvestFee, err := data[6].unsigned()
	if err != nil {
		return decimal.Zero, err
	}
	step("harvest_policy", info.Vault, "POLICY", "Vault harvest policy is unavailable or unsupported")
	policy, err := data[7].unsigned()
	if err != nil || !policy.IsUint64() || policy.Uint64() > 1 {
		return decimal.Zero, errors.New("unsupported harvest policy")
	}
	if policy.Uint64() == 1 {
		harvestFee = new(big.Int)
	}
	pf, hf := decimal.NewFromBigInt(protocolFee, -18), decimal.NewFromBigInt(harvestFee, -18)
	step("fee_bounds", *pool.AccountantAddress, "", "Accountant fee fractions are outside supported bounds")
	if pf.IsNegative() || hf.IsNegative() || pf.Add(hf).GreaterThan(decimal.RequireFromString("0.4")) {
		return decimal.Zero, errors.New("invalid fee fractions")
	}
	lockerRate, sidecarRate := decimal.Zero, decimal.Zero
	var placements []dto.ConvexPlacement
	var lockerInputs *dto.LockerRateDiagnostic
	seen := map[common.Address]bool{}
	for _, target := range targets {
		step("allocation_target", allocator, "getAllocationTargets", "Allocation target is zero or duplicated")
		if target == (common.Address{}) || seen[target] {
			return decimal.Zero, errors.New("invalid allocation target")
		}
		seen[target] = true
		if target == locker {
			step("gauge_status", info.Gauge, "is_killed", "Curve gauge status could not be read or decoded")
			out, err := s.snapshotCall(ctx, block, info.Gauge, curveGaugeABI, "is_killed")
			if err != nil || len(out) != 1 {
				return decimal.Zero, errors.New("gauge status unavailable")
			}
			killed, ok := out[0].(bool)
			if !ok {
				return decimal.Zero, errors.New("invalid gauge status")
			}
			if s.diagnostics {
				lockerInputs = &dto.LockerRateDiagnostic{Killed: killed}
			}
			if killed {
				continue
			}
			gaugeData := s.snapshotCalls(ctx, block,
				readContract(info.Gauge, curveGaugeABI, "inflation_rate"),
				readContract(common.HexToAddress(curveGaugeControllerEthereum), curveControllerABI, "gauge_relative_weight", info.Gauge, new(big.Int).SetUint64(s.snapshotTime)),
				readContract(info.Gauge, curveGaugeABI, "working_balances", locker),
				readContract(info.Gauge, curveGaugeABI, "working_supply"),
			)
			step("gauge_inflation", info.Gauge, "inflation_rate", "Curve gauge inflation rate could not be read with the supported ABI")
			inflation, err := gaugeData[0].unsigned()
			if err != nil {
				return decimal.Zero, err
			}
			step("gauge_weight", common.HexToAddress(curveGaugeControllerEthereum), "gauge_relative_weight", "Curve gauge relative weight could not be read")
			weight, err := gaugeData[1].unsigned()
			if err != nil {
				return decimal.Zero, err
			}
			step("gauge_working_balance", info.Gauge, "working_balances", "Locker working balance could not be read")
			working, err := gaugeData[2].unsigned()
			if err != nil {
				return decimal.Zero, err
			}
			step("gauge_working_supply", info.Gauge, "working_supply", "Curve gauge working supply could not be read")
			supply, err := gaugeData[3].unsigned()
			if err != nil {
				return decimal.Zero, err
			}
			if lockerInputs != nil {
				lockerInputs.InflationRaw, lockerInputs.RelativeWeightRaw = inflation.String(), weight.String()
				lockerInputs.WorkingBalanceRaw, lockerInputs.WorkingSupplyRaw = working.String(), supply.String()
			}
			if working.Sign() == 0 {
				continue
			}
			step("gauge_working_bounds", info.Gauge, "", "Curve working balance, supply or relative weight is inconsistent")
			if supply.Sign() == 0 || working.Cmp(supply) > 0 || weight.Cmp(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)) > 0 {
				return decimal.Zero, errors.New("invalid gauge working supply/weight")
			}
			lockerRate = decimal.NewFromBigInt(inflation, 0).Mul(decimal.NewFromBigInt(weight, -18)).Mul(decimal.NewFromBigInt(working, 0)).DivRound(decimal.NewFromBigInt(supply, 0), 128)
		} else {
			sidecarData := s.snapshotCalls(ctx, block,
				readContract(target, sidecarV2ABI, "ACCOUNTANT"),
				readContract(target, sidecarV2ABI, "REWARD_TOKEN"),
				readContract(target, sidecarV2ABI, "asset"),
				readContract(target, sidecarV2ABI, "rewardReceiver"),
				readContract(target, sidecarV2ABI, "PROTOCOL_CONTROLLER"),
				readContract(target, sidecarV2ABI, "BOOSTER"),
				readContract(target, sidecarV2ABI, "pid"),
				readContract(target, sidecarV2ABI, "baseRewardPool"),
			)
			step("sidecar_accountant", target, "ACCOUNTANT", "Sidecar Accountant could not be read or differs from vault Accountant")
			sidecarAccountant, err := sidecarData[0].address()
			if err != nil || sidecarAccountant != *pool.AccountantAddress {
				return decimal.Zero, errors.New("sidecar Accountant mismatch")
			}
			step("sidecar_reward_token", target, "REWARD_TOKEN", "Sidecar reward token could not be read or is unsupported")
			token, err := sidecarData[1].address()
			if err != nil || token != *pool.RewardToken {
				return decimal.Zero, errors.New("unsupported sidecar")
			}
			// Both deployed Sidecar versions expose these identity getters.
			// One version has no gauge(); verify the gauge via canonical poolInfo.
			step("sidecar_asset", target, "asset", "Sidecar asset could not be read or differs from the vault LP token")
			asset, err := sidecarData[2].address()
			if err != nil || asset != info.Asset {
				return decimal.Zero, errors.New("sidecar asset mismatch")
			}
			step("sidecar_reward_receiver", target, "rewardReceiver", "Sidecar reward receiver differs from current Controller registration")
			receiver, err := sidecarData[3].address()
			if err != nil || receiver == (common.Address{}) || receiver != info.RewardReceiver {
				return decimal.Zero, errors.New("sidecar reward receiver mismatch")
			}
			step("sidecar_controller", target, "PROTOCOL_CONTROLLER", "Sidecar ProtocolController differs from current Controller")
			controller, err := sidecarData[4].address()
			if err != nil || controller != s.controller {
				return decimal.Zero, errors.New("sidecar Controller mismatch")
			}
			step("sidecar_booster", target, "BOOSTER", "Sidecar does not use the canonical Ethereum Convex Booster")
			booster, err := sidecarData[5].address()
			if err != nil || booster != common.HexToAddress(convexBoosterEthereum) {
				return decimal.Zero, errors.New("unsupported Convex Booster")
			}
			step("sidecar_pid", target, "pid", "Sidecar Convex pool ID could not be read")
			pid, err := sidecarData[6].unsigned()
			if err != nil {
				return decimal.Zero, err
			}
			step("sidecar_reward_pool", target, "baseRewardPool", "Sidecar Convex reward pool could not be read")
			rewardPool, err := sidecarData[7].address()
			if err != nil || rewardPool == (common.Address{}) {
				return decimal.Zero, errors.New("invalid Convex reward pool")
			}
			step("sidecar_pool_identity", booster, "poolInfo", "Convex registry LP, gauge or reward pool differs from the requested pool")
			identity, err := s.snapshotCall(ctx, block, booster, convexBoosterABI, "poolInfo", pid)
			if err != nil {
				return decimal.Zero, err
			}
			if len(identity) != 6 || identity[0].(common.Address) != info.Asset || identity[2].(common.Address) != info.Gauge || identity[3].(common.Address) != rewardPool {
				return decimal.Zero, errors.New("Convex pool identity mismatch")
			}
			placements = append(placements, dto.ConvexPlacement{Address: target, PID: pid.String(), RewardPool: rewardPool})
			rewardData := s.snapshotCalls(ctx, block,
				readContract(rewardPool, convexPoolABI, "rewardToken"),
				readContract(rewardPool, convexPoolABI, "periodFinish"),
			)
			step("convex_reward_token", rewardPool, "rewardToken", "Convex reward token could not be read or differs from primary token")
			token, err = rewardData[0].address()
			if err != nil || token != *pool.RewardToken {
				return decimal.Zero, errors.New("Convex reward token mismatch")
			}
			step("convex_reward_period", rewardPool, "periodFinish", "Convex reward period could not be read or is invalid")
			finish, err := rewardData[1].unsigned()
			if err != nil || !finish.IsUint64() {
				return decimal.Zero, errors.New("invalid reward period")
			}
			if finish.Uint64() <= s.snapshotTime {
				continue
			}
			allocation := s.snapshotCalls(ctx, block,
				readContract(target, sidecarV2ABI, "balanceOf"),
				readContract(rewardPool, convexPoolABI, "totalSupply"),
				readContract(rewardPool, convexPoolABI, "rewardRate"),
			)
			step("sidecar_balance", target, "balanceOf", "Sidecar staked balance could not be read")
			balance, err := allocation[0].unsigned()
			if err != nil {
				return decimal.Zero, err
			}
			if balance.Sign() == 0 {
				continue
			}
			step("convex_supply", rewardPool, "totalSupply", "Convex supply is unavailable or inconsistent with Sidecar balance")
			supply, err := allocation[1].unsigned()
			if err != nil || supply == nil || supply.Sign() == 0 || balance.Cmp(supply) > 0 {
				return decimal.Zero, errors.New("invalid Convex supply")
			}
			step("convex_reward_rate", rewardPool, "rewardRate", "Convex reward rate could not be read")
			rate, err := allocation[2].unsigned()
			if err != nil {
				return decimal.Zero, err
			}
			sidecarRate = sidecarRate.Add(decimal.NewFromBigInt(rate, 0).Mul(decimal.NewFromBigInt(balance, 0)).DivRound(decimal.NewFromBigInt(supply, 0), 128))
		}
	}
	step("reward_decimals", *pool.RewardToken, "decimals", "Primary reward token decimals could not be read or are unsupported")
	decimals, err := data[8].unsigned()
	if err != nil || decimals.Uint64() > 255 {
		return decimal.Zero, errors.New("reward decimals unavailable")
	}
	net := netPrimaryRate(lockerRate, sidecarRate, pf, hf)
	if s.diagnostics {
		shift := -int32(decimals.Uint64())
		pool.Diagnostics = &dto.StakeDAOPoolDiagnostics{Primary: &dto.PrimaryRateDiagnostic{
			Unit: "reward tokens/second", Locker: locker, LockerInputs: lockerInputs,
			LockerGrossRate: lockerRate.Shift(shift).String(), ConvexGrossRate: sidecarRate.Shift(shift).String(),
			ProtocolFeeFraction: pf.String(), HarvestFeeFraction: hf.String(),
			ProtocolFeeRate: lockerRate.Mul(pf).Shift(shift).String(),
			HarvestFeeRate:  lockerRate.Add(sidecarRate).Mul(hf).Shift(shift).String(),
			NetRate:         net.Shift(shift).String(), Sidecars: placements,
		}}
	}
	return net.Shift(-int32(decimals.Uint64())), nil
}

func netPrimaryRate(locker, sidecar, protocolFee, harvestFee decimal.Decimal) decimal.Decimal {
	return locker.Add(sidecar).Sub(locker.Mul(protocolFee)).Sub(locker.Add(sidecar).Mul(harvestFee))
}

func (s *StakeDAOService) valueRewards(ctx context.Context, pool *dto.StakeDAOPool) []dto.StakeDAOPoolError {
	if pool.TVL == nil || *pool.TVL <= 0 {
		issue := poolIssue(pool.GaugeAddress, "apr", "Positive USD TVL is required for APR")
		issue.Code = "apr_requires_tvl"
		if pool.TVL != nil && *pool.TVL == 0 {
			issue.Code = "empty_vault"
		}
		return []dto.StakeDAOPoolError{issue}
	}
	complete := pool.RewardsComplete
	primaryFound := false
	total := decimal.Zero
	valued := 0
	var issues []dto.StakeDAOPoolError
	for i := range pool.Rewards {
		reward := &pool.Rewards[i]
		if reward.Source == "curve-primary-net" {
			primaryFound = true
		}
		if reward.RatePerSecond == nil {
			complete = false
			continue
		}
		rate, err := decimal.NewFromString(*reward.RatePerSecond)
		if err != nil || rate.IsNegative() {
			complete = false
			continue
		}
		apr := decimal.Zero
		if rate.IsPositive() {
			if s.prices == nil {
				complete = false
				issue := poolIssue(pool.GaugeAddress, "apr", "Active reward token USD price is unavailable")
				issue.Code = "reward_price_missing"
				issues = append(issues, issue)
				continue
			}
			price, err := s.valuationPrice(ctx, pool, reward.Token)
			if err != nil || !price.IsPositive() {
				complete = false
				issue := poolIssue(pool.GaugeAddress, "apr", "Active reward token USD price is unavailable")
				issue.Code = "reward_price_missing"
				issues = append(issues, issue)
				continue
			}
			apr = rate.Mul(price).Mul(decimal.NewFromInt(31536000)).DivRound(decimal.NewFromFloat(*pool.TVL), 128).Mul(decimal.NewFromInt(100))
		}
		value, _ := apr.Float64()
		if math.IsInf(value, 0) || math.IsNaN(value) {
			complete = false
			continue
		}
		reward.APR = &value
		total = total.Add(apr)
		valued++
	}
	if valued > 0 {
		value, _ := total.Float64()
		if !math.IsInf(value, 0) && !math.IsNaN(value) {
			pool.APR = &value
			pool.APRStatus = "partial"
			if complete && primaryFound {
				pool.APRStatus = "available"
			}
		}
	}
	return issues
}
