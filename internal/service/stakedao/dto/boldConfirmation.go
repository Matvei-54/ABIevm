package dto

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// Test policy for a sampled historical spot median, not a Uniswap oracle TWAP.
type BOLDConfirmationPolicy struct {
	Version                 int    `json:"version"`
	Samples                 int    `json:"samples"`
	BlockStep               uint64 `json:"blockStep"`
	MinWindowSeconds        uint64 `json:"minWindowSeconds"`
	MaxWindowSeconds        uint64 `json:"maxWindowSeconds"`
	MaxSampleGapSeconds     uint64 `json:"maxSampleGapSeconds"`
	MaxDeviationPercent     string `json:"maxDeviationPercent"`
	VolumeLookbackSeconds   uint64 `json:"volumeLookbackSeconds"`
	MinimumVolumeUSDC       string `json:"minimumVolumeUsdc"`
	RequiredActivityBuckets int    `json:"requiredActivityBuckets"`
	MaxLastSwapAgeSeconds   uint64 `json:"maxLastSwapAgeSeconds"`
	DepthProbeUSDC          string `json:"depthProbeUsdc"`
	MaxDepthLossPercent     string `json:"maxDepthLossPercent"`
	MinimumCurveSideUSD     string `json:"minimumCurveSideUsd"`
	QuoteTTLSeconds         uint64 `json:"quoteTtlSeconds"`
}

type BOLDConfirmation struct {
	Status                     string                   `json:"status"`
	Reason                     string                   `json:"reason,omitempty"`
	Retryable                  bool                     `json:"retryable"`
	Source                     string                   `json:"source"`
	ConfirmationMethod         string                   `json:"confirmationMethod"`
	Policy                     BOLDConfirmationPolicy   `json:"policy"`
	BlockNumber                uint64                   `json:"blockNumber"`
	BlockHash                  common.Hash              `json:"blockHash" swaggertype:"string"`
	BlockTimestamp             uint64                   `json:"blockTimestamp"`
	ReadAt                     time.Time                `json:"readAt"`
	CacheHit                   bool                     `json:"cacheHit"`
	Attempt                    int                      `json:"attempt"`
	CurvePool                  common.Address           `json:"curvePool" swaggertype:"string"`
	UniswapPool                common.Address           `json:"uniswapPool" swaggertype:"string"`
	Factory                    common.Address           `json:"factory" swaggertype:"string"`
	Quoter                     common.Address           `json:"quoter" swaggertype:"string"`
	CurveObservationTimestamp  *uint64                  `json:"curveObservationTimestamp"`
	CurveObservationAgeSeconds *uint64                  `json:"curveObservationAgeSeconds"`
	CurveEMARaw                *string                  `json:"curveEmaRaw"`
	CurveUSDCPerBOLD           *string                  `json:"curveUsdcPerBold"`
	MedianUSDCPerBOLD          *string                  `json:"medianUsdcPerBold"`
	DeviationPercent           *string                  `json:"deviationPercent"`
	USDCUSD                    *string                  `json:"usdcUsd"`
	USDFeed                    common.Address           `json:"usdFeed" swaggertype:"string"`
	USDFeedUpdatedAt           *uint64                  `json:"usdFeedUpdatedAt"`
	USD                        *string                  `json:"usd"`
	ValidUntil                 *time.Time               `json:"validUntil"`
	WindowStartBlock           uint64                   `json:"windowStartBlock"`
	WindowStartTimestamp       uint64                   `json:"windowStartTimestamp"`
	WindowSeconds              uint64                   `json:"windowSeconds"`
	Samples                    []BOLDConfirmationSample `json:"samples"`
	VolumeUSDC                 string                   `json:"volumeUsdc"`
	WindowVolumeUSDC           string                   `json:"windowVolumeUsdc"`
	Swaps                      int                      `json:"swaps"`
	WindowSwapBlocks           int                      `json:"windowSwapBlocks"`
	ActivityBuckets            []int                    `json:"activityBuckets"`
	LastSwapTimestamp          *uint64                  `json:"lastSwapTimestamp"`
	Depth                      []BOLDConfirmationDepth  `json:"depth"`
	RPCAttempts                int64                    `json:"rpcAttempts"`
	FailedContract             common.Address           `json:"failedContract,omitempty" swaggertype:"string"`
	FailedMethod               string                   `json:"failedMethod,omitempty"`
	FailedBlock                uint64                   `json:"failedBlock,omitempty"`
	HTTPStatus                 int                      `json:"httpStatus,omitempty"`
	RPCCode                    *int                     `json:"rpcCode,omitempty"`
}

type BOLDConfirmationSample struct {
	BlockNumber        uint64      `json:"blockNumber"`
	BlockHash          common.Hash `json:"blockHash" swaggertype:"string"`
	Timestamp          uint64      `json:"timestamp"`
	SqrtPriceX96       string      `json:"sqrtPriceX96"`
	ActiveLiquidityRaw string      `json:"activeLiquidityRaw"`
	USDCPerBOLD        string      `json:"usdcPerBold"`
}

type BOLDConfirmationDepth struct {
	TokenIn          common.Address `json:"tokenIn" swaggertype:"string"`
	AmountInRaw      string         `json:"amountInRaw"`
	AmountOutRaw     string         `json:"amountOutRaw"`
	DeviationPercent string         `json:"deviationPercent"`
}
