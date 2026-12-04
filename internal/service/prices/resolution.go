package prices

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
)

// Resolution describes one requested root token. Observe is request-local and
// may run concurrently. No provider text, URL or RPC error data is exported.
type Resolution struct {
	Token               common.Address `json:"token" swaggertype:"string"`
	BlockNumber         uint64         `json:"blockNumber"`
	Route               string         `json:"route"`
	Status              string         `json:"status"`
	Reason              string         `json:"reason,omitempty"`
	Contract            common.Address `json:"contract,omitempty" swaggertype:"string"`
	Method              string         `json:"method,omitempty"`
	HTTPStatus          int            `json:"httpStatus,omitempty"`
	RPCCode             int            `json:"rpcCode,omitempty"`
	ElapsedMilliseconds int64          `json:"elapsedMilliseconds"`
}

type resolutionFailure struct {
	info  Resolution
	cause error
}

func (e *resolutionFailure) Error() string { return e.cause.Error() }
func (e *resolutionFailure) Unwrap() error { return e.cause }

type validationFailure string

func (e validationFailure) Error() string { return string(e) }

func PriceRoute(token common.Address) string {
	if route, ok := ethereumPinnedPriceRoutes[token]; ok {
		switch route.kind {
		case pinnedCurveNG:
			return "curve_ng_nav"
		case pinnedCurveMeta:
			return "curve_meta_nav"
		case pinnedCurveEMA:
			return "curve_ema_usd"
		case pinnedChainlinkETH:
			return "chainlink_cross_usd"
		}
	}
	return "chainlink_or_derived"
}

func safeResolutionFailure(err error, contract common.Address, method string) Resolution {
	var previous *resolutionFailure
	if errors.As(err, &previous) {
		return previous.info
	}
	info := Resolution{Status: "failed", Reason: "unsupported_or_invalid_data", Contract: contract, Method: method}
	var check validationFailure
	var httpErr rpc.HTTPError
	var rpcErr rpc.Error
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		info.Status, info.Reason = "interrupted", "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		info.Status, info.Reason = "interrupted", "canceled"
	case errors.As(err, &check):
		info.Reason = string(check)
	case errors.As(err, &httpErr):
		info.Reason, info.HTTPStatus = "rpc_http_error", httpErr.StatusCode
	case errors.As(err, &netErr):
		info.Reason = "rpc_transport_error"
	case errors.As(err, &rpcErr):
		info.Reason, info.RPCCode = "rpc_error", rpcErr.ErrorCode()
		if isPriceProbeRevert(err) {
			info.Reason = "contract_revert"
		}
	}
	return info
}

func (r *contractResolver) resolveObserved(token common.Address) (Quote, error) {
	start := time.Now()
	r.lastContract, r.lastMethod = common.Address{}, ""
	q, err := r.price(token, 0)
	if r.snapshot.Observe != nil {
		info := Resolution{Status: "available"}
		if err != nil {
			info = safeResolutionFailure(err, r.lastContract, r.lastMethod)
		}
		info.Token, info.BlockNumber, info.Route = token, r.snapshot.Block, PriceRoute(token)
		info.ElapsedMilliseconds = time.Since(start).Milliseconds()
		r.snapshot.Observe(info)
	}
	return q, err
}
