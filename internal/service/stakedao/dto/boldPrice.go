package dto

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// Supplemental reads explain a price-route rejection; they never admit a quote.
// Status describes the completeness of these reads, not price availability.
type BOLDPriceDiagnostic struct {
	Status               string          `json:"status"`
	Scope                string          `json:"scope"`
	OriginalRouteReason  string          `json:"originalRouteReason"`
	Pool                 common.Address  `json:"pool" swaggertype:"string"`
	Token                common.Address  `json:"token" swaggertype:"string"`
	BlockNumber          uint64          `json:"blockNumber"`
	BlockHash            common.Hash     `json:"blockHash" swaggertype:"string"`
	BlockTimestamp       uint64          `json:"blockTimestamp"`
	ReadAt               time.Time       `json:"readAt"`
	CacheHit             bool            `json:"cacheHit"`
	ReadAttempt          int             `json:"readAttempt"`
	MaxReadAttempts      int             `json:"maxReadAttempts"`
	TimestampEncoding    string          `json:"timestampEncoding"`
	MaLastTimeRaw        *string         `json:"maLastTimeRaw"`
	PriceTimestampRaw    *string         `json:"priceTimestampRaw"`
	Upper128BitsRaw      *string         `json:"upper128BitsRaw"`
	ObservationTimestamp *uint64         `json:"observationTimestamp"`
	AgeSeconds           *uint64         `json:"ageSeconds"`
	MaxAgeSeconds        uint64          `json:"maxAgeSeconds"`
	ClockStatus          string          `json:"clockStatus"`
	Reason               string          `json:"reason,omitempty"`
	MaExpTimeRaw         *string         `json:"maExpTimeRaw"`
	WindowSeconds        *uint64         `json:"windowSeconds"`
	WindowStatus         string          `json:"windowStatus"`
	WindowReason         string          `json:"windowReason,omitempty"`
	PriceOracleRaw       *string         `json:"priceOracleRaw"`
	OracleStatus         string          `json:"oracleStatus"`
	Reads                []BOLDPriceRead `json:"reads"`
}

type BOLDPriceRead struct {
	Method     string `json:"method"`
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	HTTPStatus int    `json:"httpStatus,omitempty"`
	RPCCode    *int   `json:"rpcCode,omitempty"`
}
