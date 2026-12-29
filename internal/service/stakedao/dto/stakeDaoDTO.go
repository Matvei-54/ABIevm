package dto

import (
	"time"

	"ABIevm/internal/service/prices"

	"github.com/ethereum/go-ethereum/common"
)

type StakeDAOPool struct {
	CurrentFreshness *CalculationPoolFreshness `json:"currentFreshness,omitempty"`
	GaugeAddress     common.Address            `json:"gaugeAddress" swaggertype:"string"`
	VaultAddress     common.Address            `json:"vaultAddress" swaggertype:"string"`
	AssetAddress     common.Address            `json:"assetAddress" swaggertype:"string"`
	RewardReceiver   common.Address            `json:"rewardReceiver" swaggertype:"string"`
	ProtocolID       string                    `json:"protocolId"`

	Name        string `json:"name"`
	Symbol      string `json:"symbol"`
	AssetSymbol string `json:"assetSymbol"`

	// AssetAmount is an exact decimal quantity of the underlying token, not USD TVL.
	AssetAmount   *string                  `json:"assetAmount"`
	AssetDecimals *uint8                   `json:"assetDecimals"`
	TVL           *float64                 `json:"tvl"`
	APR           *float64                 `json:"apr"`
	APRStatus     string                   `json:"aprStatus"`
	APRReasons    []string                 `json:"aprReasons,omitempty"`
	APY           *float64                 `json:"apy"`
	APYScope      string                   `json:"apyScope"`
	Allocation    *StakeDAOAllocation      `json:"allocation,omitempty"`
	Diagnostics   *StakeDAOPoolDiagnostics `json:"diagnostics,omitempty"`
	Yield         *StakeDAOYieldBreakdown  `json:"yieldBreakdown,omitempty"`
	State         *StakeDAOPoolState       `json:"state,omitempty"`

	RewardMechanism     string           `json:"rewardMechanism"`
	AccountantAddress   *common.Address  `json:"accountantAddress" swaggertype:"string"`
	RewardToken         *common.Address  `json:"rewardToken" swaggertype:"string"`
	APRScope            string           `json:"aprScope"`
	Rewards             []StakeDAOReward `json:"rewards"`
	RewardsComplete     bool             `json:"-"`
	VaultExtrasComplete bool             `json:"-"`
	//	ChainID     int64          `json:"chainId"`
	Source    string    `json:"source"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Components have different scopes. Gauge projection is upstream of possible
// vault distributions and must never be summed with vault-extra automatically.
type StakeDAOYieldBreakdown struct {
	BOLDHistorical *StakeDAOHistoricalYield `json:"boldHistorical,omitempty"`
	Status         string                   `json:"status"`
	IncludedInAPR  []string                 `json:"includedInApr"`
	CRV            StakeDAOAPRComponent     `json:"crv"`
	VaultExtra     StakeDAOAPRComponent     `json:"vaultExtra"`
	GaugeExtra     StakeDAOGaugeYield       `json:"gaugeExtra"`
	Merkl          StakeDAOAPRComponent     `json:"merkl"`
	Trading        StakeDAOTradingYield     `json:"trading"`
}

// A separately dated observation of additional BOLD rewards. APR is an exact
// decimal string as in the automation report; it never enters IncludedInAPR.
type StakeDAOHistoricalYield struct {
	APR             *string        `json:"apr"`
	Status          string         `json:"status"`
	Source          string         `json:"source"`
	Scope           string         `json:"scope"`
	CampaignID      *uint64        `json:"campaignId"`
	RewardToken     common.Address `json:"rewardToken" swaggertype:"string"`
	PeriodStart     *uint64        `json:"periodStart"`
	PeriodEnd       *uint64        `json:"periodEnd"`
	SnapshotBlock   *uint64        `json:"snapshotBlock"`
	SnapshotHash    *common.Hash   `json:"snapshotHash" swaggertype:"string"`
	Root            *common.Hash   `json:"root" swaggertype:"string"`
	Model           string         `json:"model,omitempty"`
	DistributionURL string         `json:"distributionUrl,omitempty"`
	MerkleURL       string         `json:"merkleUrl,omitempty"`
	Assumptions     []string       `json:"assumptions,omitempty"`
	Reasons         []string       `json:"reasons,omitempty"`
}

type StakeDAOAPRComponent struct {
	APR     *float64 `json:"apr"`
	Status  string   `json:"status"`
	Source  string   `json:"source"`
	Scope   string   `json:"scope"`
	Reasons []string `json:"reasons,omitempty"`
}

type StakeDAOTradingYield struct {
	Estimate   *WeETHHistoricalFeeEstimate `json:"estimate,omitempty"`
	APY        *float64                    `json:"apy"`
	Status     string                      `json:"status"`
	Source     string                      `json:"source"`
	WindowDays *int                        `json:"windowDays"`
	Reasons    []string                    `json:"reasons,omitempty"`
	Scope      string                      `json:"scope"`
	Pool       *common.Address             `json:"pool" swaggertype:"string"`
	Windows    []StakeDAOTradingWindow     `json:"windows,omitempty"`
}

type StakeDAOTradingWindow struct {
	WindowDays            int          `json:"windowDays"`
	APY                   *float64     `json:"apy"`
	ObservedReturnPercent *float64     `json:"observedReturnPercent"`
	Status                string       `json:"status"`
	StartBlock            *uint64      `json:"startBlock"`
	EndBlock              uint64       `json:"endBlock"`
	StartTimestamp        *uint64      `json:"startTimestamp"`
	EndTimestamp          uint64       `json:"endTimestamp"`
	StartBlockHash        *common.Hash `json:"startBlockHash" swaggertype:"string"`
	EndBlockHash          common.Hash  `json:"endBlockHash" swaggertype:"string"`
	CoveredSeconds        *uint64      `json:"coveredSeconds"`
	StartVirtualPrice     *string      `json:"startVirtualPrice"`
	EndVirtualPrice       *string      `json:"endVirtualPrice"`
	Reasons               []string     `json:"reasons,omitempty"`
}

type StakeDAOGaugeYield struct {
	StakeDAOAPRComponent
	Contract    common.Address        `json:"contract" swaggertype:"string"`
	TotalSupply *string               `json:"totalSupply"`
	Rewards     []StakeDAOGaugeReward `json:"rewards"`
}

// RatePerSecond is the global gauge emission, not the vault's payout rate.
type StakeDAOGaugeReward struct {
	Token              common.Address `json:"token" swaggertype:"string"`
	RatePerSecond      *string        `json:"globalRatePerSecond"`
	PeriodFinish       *uint64        `json:"periodFinish"`
	APR                *float64       `json:"apr"`
	DistributionStatus string         `json:"distributionStatus"`
	Reason             string         `json:"reason,omitempty"`
}

// Quantities are exact LP amounts, not USD. Surplus does not increase vault TVL.
type StakeDAOAllocation struct {
	AccountedAssets string `json:"accountedAssets"`
	PhysicalAssets  string `json:"physicalAssets"`
	SurplusAssets   string `json:"surplusAssets"`
	Status          string `json:"status"` // covered, surplus, deficit, unverified
}

type StakeDAOReward struct {
	Token         common.Address `json:"token" swaggertype:"string"`
	Source        string         `json:"source"`
	RatePerSecond *string        `json:"ratePerSecond"`
	PeriodFinish  *uint64        `json:"periodFinish"`
	APR           *float64       `json:"apr"`
	// Extra rewards describe the vault's actual distribution, not a projected mint.
	DistributionStatus string `json:"distributionStatus,omitempty"`
}

type StakeDAOPoolsResponse struct {
	PoolReads            *StakeDAOPoolReads       `json:"poolReads,omitempty"`
	PriceResolution      *StakeDAOPriceResolution `json:"priceResolution,omitempty"`
	RequestedBlockNumber *uint64                  `json:"requestedBlockNumber,omitempty"`
	Network              string                   `json:"network"`
	BlockNumber          uint64                   `json:"blockNumber"`
	BlockTimestamp       uint64                   `json:"blockTimestamp,omitempty"`
	BlockHash            *common.Hash             `json:"blockHash,omitempty" swaggertype:"string"`
	StrictPrices         bool                     `json:"strictPrices,omitempty"`
	RPCAttempts          int                      `json:"rpcAttempts,omitempty"`
	Pools                []StakeDAOPool           `json:"pools"`
	Errors               []StakeDAOPoolError      `json:"errors,omitempty"`
	// Internal carrier for the bounded state-only path; never a second public schema.
	StateRecords []StakeDAOGaugeState `json:"-"`
}

// Factual snapshot flags, independent of APR completeness. Null means unknown
// or not applicable; there is deliberately no aggregate "active" boolean.
type StakeDAOPoolState struct {
	BlockNumber       uint64               `json:"blockNumber"`
	Registered        *bool                `json:"registered"`
	Shutdown          *bool                `json:"shutdown"`
	ProtocolPaused    *bool                `json:"protocolPaused"`
	GaugeKilled       *bool                `json:"gaugeKilled"`
	HasAssets         *bool                `json:"hasAssets"`
	CRVRelativeWeight *string              `json:"crvRelativeWeight"`
	HasCRVWeight      *bool                `json:"hasCrvWeight"`
	Issues            []StakeDAOStateIssue `json:"issues,omitempty"`
}

type StakeDAOStateIssue struct {
	Field    string         `json:"field"`
	Code     string         `json:"code"`
	Contract common.Address `json:"contract" swaggertype:"string"`
	Method   string         `json:"method"`
}

type StakeDAOGaugeState struct {
	GaugeAddress common.Address    `json:"gaugeAddress" swaggertype:"string"`
	VaultAddress *common.Address   `json:"vaultAddress" swaggertype:"string"`
	AssetAmount  *string           `json:"assetAmount"`
	State        StakeDAOPoolState `json:"state"`
}

type StakeDAOPoolStatesResponse struct {
	Network        string               `json:"network"`
	BlockNumber    uint64               `json:"blockNumber"`
	BlockTimestamp uint64               `json:"blockTimestamp"`
	BlockHash      *common.Hash         `json:"blockHash" swaggertype:"string"`
	RPCAttempts    int                  `json:"rpcAttempts"`
	Gauges         []StakeDAOGaugeState `json:"gauges"`
}

type StakeDAOPoolError struct {
	GaugeAddress common.Address  `json:"gaugeAddress" swaggertype:"string"`
	Field        string          `json:"field"`
	Message      string          `json:"message"`
	Code         string          `json:"code,omitempty"`
	Stage        string          `json:"stage,omitempty"`
	Contract     *common.Address `json:"contract,omitempty" swaggertype:"string"`
	Method       string          `json:"method,omitempty"`
}

// The public list keeps calculation internals in the optional detailed view.
// Address is the StakeDAO vault; Status describes APR completeness, not activity.
type StakeDAOPoolSummary struct {
	Name    string         `json:"name"`
	APR     *float64       `json:"apr"`
	Symbol  string         `json:"symbol"`
	Address common.Address `json:"address" swaggertype:"string"`
	APY     *float64       `json:"apy"`
	Status  string         `json:"status"`
}

type StakeDAOPoolsSummaryResponse struct {
	PoolReads       *StakeDAOPoolReads       `json:"poolReads,omitempty"`
	PriceResolution *StakeDAOPriceResolution `json:"priceResolution,omitempty"`
	Network         string                   `json:"network"`
	BlockNumber     uint64                   `json:"blockNumber"`
	Pools           []StakeDAOPoolSummary    `json:"pools"`
}

func (r *StakeDAOPoolsResponse) Summary() StakeDAOPoolsSummaryResponse {
	result := StakeDAOPoolsSummaryResponse{Network: r.Network, BlockNumber: r.BlockNumber, PriceResolution: r.PriceResolution, PoolReads: r.PoolReads, Pools: make([]StakeDAOPoolSummary, 0, len(r.Pools))}
	for _, pool := range r.Pools {
		result.Pools = append(result.Pools, StakeDAOPoolSummary{
			Name: pool.Name, APR: pool.APR, Symbol: pool.Symbol,
			Address: pool.VaultAddress, APY: pool.APY, Status: pool.APRStatus,
		})
	}
	return result
}

type StakeDAOPriceResolution struct {
	EMARoutes           []EMARouteDiagnostic `json:"emaRoutes,omitempty"`
	APIPrices           []APIPriceCheck      `json:"apiPrices,omitempty"`
	Tokens              []prices.Resolution  `json:"tokens,omitempty"`
	Status              string               `json:"status"`
	Reason              string               `json:"reason,omitempty"`
	Requested           int                  `json:"tokensRequested"`
	Available           int                  `json:"tokensAvailable"`
	BudgetSeconds       float64              `json:"budgetSeconds"`
	ElapsedMilliseconds int64                `json:"elapsedMilliseconds"`
}

// Request-local counts for the pools stage, not price/history RPCs.
type StakeDAOPoolReads struct {
	Workers             int     `json:"workers"`
	Batches             int     `json:"batches"`
	GettersSent         int     `json:"gettersSent"`
	GetterRequests      int     `json:"getterRequests"`
	UniqueGetters       int     `json:"uniqueGetters"`
	AverageBatchSize    float64 `json:"averageBatchSize"`
	PeakInFlight        int     `json:"peakInFlight"`
	ElapsedMilliseconds int64   `json:"elapsedMilliseconds"`
}

// Original API timestamps are retained even for rejected stale responses.
type APIPriceCheck struct {
	FetchedAt       *time.Time     `json:"fetchedAt,omitempty"`
	OnchainReason   string         `json:"onchainReason,omitempty"`
	AgeSeconds      *int64         `json:"ageSeconds,omitempty"`
	FreshnessStatus string         `json:"freshnessStatus"`
	MaxAgeSeconds   int64          `json:"maxAgeSeconds"`
	ValidUntil      *time.Time     `json:"validUntil,omitempty"`
	Token           common.Address `json:"token" swaggertype:"string"`
	Source          string         `json:"source"`
	Status          string         `json:"status"`
	Reason          string         `json:"reason,omitempty"`
	USD             *string        `json:"usd,omitempty"`
	UpdatedAt       *time.Time     `json:"updatedAt,omitempty"`
}
