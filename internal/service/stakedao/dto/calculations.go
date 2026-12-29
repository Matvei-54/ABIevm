package dto

import (
	"time"

	"ABIevm/internal/service/prices"
)

// Processing completeness is independent of whether a yield is available.
type StakeDAOCalculationProgress struct {
	TotalPrices       int `json:"totalPrices"`
	AvailablePrices   int `json:"availablePrices"`
	UnavailablePrices int `json:"unavailablePrices"`
	PendingPrices     int `json:"pendingPrices"`
	RetryablePrices   int `json:"retryablePrices"`
	PendingHistory    int `json:"pendingHistory"`
}

type StakeDAOCalculationTask struct {
	prices.Resolution
	Attempts int `json:"attempts"`
}

type StakeDAOCalculationResponse struct {
	StakeDAOPoolsResponse
	CalculationID  string                      `json:"calculationId"`
	Stage          string                      `json:"stage"`
	Status         string                      `json:"status"`
	Storage        string                      `json:"storage"`
	CreatedAt      time.Time                   `json:"createdAt"`
	ExpiresAt      time.Time                   `json:"expiresAt"`
	Progress       StakeDAOCalculationProgress `json:"progress"`
	PriceTasks     []StakeDAOCalculationTask   `json:"priceTasks"`
	LastStep       *StakeDAOPriceResolution    `json:"lastStep,omitempty"`
	ValuationScope string                      `json:"valuationScope"`
	Freshness      CalculationFreshness        `json:"freshness"`
}

type CalculationFreshness struct {
	Status                string    `json:"status"`
	EvaluatedAt           time.Time `json:"evaluatedAt"`
	SnapshotBlockNumber   uint64    `json:"snapshotBlockNumber"`
	SnapshotTimestamp     time.Time `json:"snapshotTimestamp"`
	SnapshotAgeSeconds    int64     `json:"snapshotAgeSeconds"`
	SnapshotStatus        string    `json:"snapshotStatus"`
	MaxSnapshotAgeSeconds int64     `json:"maxSnapshotAgeSeconds"`
	FreshPools            int       `json:"freshPools"`
	StalePools            int       `json:"stalePools"`
	UnavailablePools      int       `json:"unavailablePools"`
	ExpiredAPIQuotes      int       `json:"expiredApiQuotes"`
}

// Current usability is separate from TVL/APR calculated on the prepared block.
type CalculationPoolFreshness struct {
	Status              string     `json:"status"`
	CurrentTVLAvailable bool       `json:"currentTvlAvailable"`
	CurrentAPRAvailable bool       `json:"currentAprAvailable"`
	ValidUntil          *time.Time `json:"validUntil,omitempty"`
	Reasons             []string   `json:"reasons,omitempty"`
}
