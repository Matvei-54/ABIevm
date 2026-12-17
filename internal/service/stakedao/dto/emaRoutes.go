package dto

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// Request-local evidence for a reviewed market-price route, not a peg or NAV.
type EMARouteDiagnostic struct {
	Token                 common.Address `json:"token" swaggertype:"string"`
	Pool                  common.Address `json:"pool" swaggertype:"string"`
	Source                string         `json:"source"`
	BlockNumber           uint64         `json:"blockNumber"`
	RequestedBlockNumber  uint64         `json:"requestedBlockNumber"`
	Status                string         `json:"status"`
	Reason                string         `json:"reason,omitempty"`
	CacheHit              bool           `json:"cacheHit"`
	FailedContract        common.Address `json:"failedContract,omitempty" swaggertype:"string"`
	FailedMethod          string         `json:"failedMethod,omitempty"`
	HTTPStatus            int            `json:"httpStatus,omitempty"`
	RPCCode               int            `json:"rpcCode,omitempty"`
	Formula               string         `json:"formula"`
	Normalization         string         `json:"normalization,omitempty"`
	CodeVerified          bool           `json:"codeVerified"`
	Rates                 []string       `json:"rates,omitempty"`
	EMARaw                string         `json:"emaRaw,omitempty"`
	ObservationTimestamp  *uint64        `json:"observationTimestamp,omitempty"`
	AgeReferenceTimestamp uint64         `json:"ageReferenceTimestamp"`
	ObservationAge        *int64         `json:"observationAgeSeconds,omitempty"`
	MaxObservationAge     int64          `json:"maxObservationAgeSeconds"`
	WindowSeconds         *uint64        `json:"windowSeconds,omitempty"`
	MinimumSideUSD        string         `json:"minimumSideUsd"`
	Sides                 []EMASide      `json:"sides,omitempty"`
	Anchor                *EMAAnchor     `json:"anchor,omitempty"`
	USD                   *string        `json:"usd,omitempty"`
	ValidUntil            *time.Time     `json:"validUntil,omitempty"`
}

type EMASide struct {
	Token      common.Address `json:"token" swaggertype:"string"`
	Decimals   uint8          `json:"decimals"`
	BalanceRaw string         `json:"balanceRaw"`
	ValueUSD   string         `json:"valueUsd"`
}

type EMAAnchor struct {
	Token      common.Address `json:"token" swaggertype:"string"`
	Feed       common.Address `json:"feed" swaggertype:"string"`
	Decimals   uint8          `json:"decimals"`
	RoundID    string         `json:"roundId"`
	USD        string         `json:"usd"`
	UpdatedAt  uint64         `json:"updatedAt"`
	AgeSeconds int64          `json:"ageSeconds"`
	MaxAge     int64          `json:"maxAgeSeconds"`
	ValidUntil time.Time      `json:"validUntil"`
}
