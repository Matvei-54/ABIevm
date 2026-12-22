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
	CalculationID string                      `json:"calculationId"`
	Stage         string                      `json:"stage"`
	Status        string                      `json:"status"`
	Storage       string                      `json:"storage"`
	CreatedAt     time.Time                   `json:"createdAt"`
	ExpiresAt     time.Time                   `json:"expiresAt"`
	Progress      StakeDAOCalculationProgress `json:"progress"`
	PriceTasks    []StakeDAOCalculationTask   `json:"priceTasks"`
	LastStep      *StakeDAOPriceResolution    `json:"lastStep,omitempty"`
}
