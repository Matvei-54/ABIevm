package stakedao

import (
	"context"
	"errors"
	"math/big"
	"net"
	"strings"
	"time"

	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

const boldPriceDiagnosticBudget = 6 * time.Second
const boldClockRouteRejection = "ema_observation_invalid_or_stale"

// These direct, read-only getters preserve the original pricing call context.
// No price/TVL/APR is computed and no policy or quote cache is changed here.
const boldPriceDiagnosticABI = `[
{"type":"function","name":"ma_last_time","inputs":[],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"ma_exp_time","inputs":[],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"price_oracle","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]}
]`

var boldPriceDiagnosticMethods = func() abi.ABI {
	a, err := abi.JSON(strings.NewReader(boldPriceDiagnosticABI))
	if err != nil {
		panic(err)
	}
	return a
}()

func isBOLDPricePool(p dto.StakeDAOPool) bool {
	return p.GaugeAddress == boldRouteGauge && p.AssetAddress == boldYieldAsset && p.ProtocolID == "0xc715e373"
}

func needsBOLDPriceDiagnostic(pools []dto.StakeDAOPool, tasks []dto.StakeDAOCalculationTask) bool {
	selected := false
	for _, pool := range pools {
		if isBOLDPricePool(pool) {
			selected = true
			break
		}
	}
	if !selected {
		return false
	}
	for _, task := range tasks {
		if (task.Token == boldRouteToken || task.Token == boldYieldAsset) && task.Contract == boldYieldAsset &&
			task.Method == "ma_last_time" && task.Reason == boldClockRouteRejection {
			return true
		}
	}
	return false
}

func (s *StakeDAOService) calculationBOLDPriceDiagnostic(ctx context.Context, e *calculation, tasks []dto.StakeDAOCalculationTask) (*dto.BOLDPriceDiagnostic, int) {
	if s.chainID != 1 || !needsBOLDPriceDiagnostic(e.raw.Pools, tasks) {
		return e.boldPrice, e.boldPriceAttempts
	}
	if e.boldPrice != nil && (e.boldPrice.Status == "complete" || e.boldPriceAttempts >= calculationMaxAttempts) {
		copy := *e.boldPrice
		copy.CacheHit = true
		return &copy, e.boldPriceAttempts
	}
	if p := progressFrom(ctx); p != nil {
		p.setStage("bold_price_diagnostics")
	}
	readCtx, cancel, _ := loadStageContext(ctx, boldPriceDiagnosticBudget, 15*time.Second)
	defer cancel()
	d := s.readBOLDPriceDiagnostic(readCtx, e.header)
	d.ReadAttempt, d.MaxReadAttempts = e.boldPriceAttempts+1, calculationMaxAttempts
	return d, d.ReadAttempt
}

func (s *StakeDAOService) readBOLDPriceDiagnostic(ctx context.Context, header *types.Header) *dto.BOLDPriceDiagnostic {
	d := &dto.BOLDPriceDiagnostic{Status: "unavailable", Scope: "read_only_clock_and_oracle_values",
		OriginalRouteReason: boldClockRouteRejection, Pool: boldYieldAsset, Token: boldRouteToken,
		ReadAt: time.Now().UTC(), TimestampEncoding: "price_timestamp_in_lower_128_bits",
		MaxAgeSeconds: uint64(stakeDAOEMAMaxAge / time.Second), ClockStatus: "unavailable",
		Reason: "ma_last_time_unavailable", WindowStatus: "unavailable", OracleStatus: "unavailable",
		Reads: make([]dto.BOLDPriceRead, 0, 3)}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Sign() <= 0 || header.Time == 0 {
		d.Reason = "diagnostic_snapshot_invalid"
		return d
	}
	d.BlockNumber, d.BlockHash, d.BlockTimestamp = header.Number.Uint64(), header.Hash(), header.Time
	packed, read := s.boldPriceDiagnosticUint(ctx, header.Number, "ma_last_time", "ma_last_time")
	d.Reads = append(d.Reads, read)
	if packed != nil {
		decodeBOLDPriceClock(d, packed)
	}
	window, read := s.boldPriceDiagnosticUint(ctx, header.Number, "ma_exp_time", "ma_exp_time")
	d.Reads = append(d.Reads, read)
	if window != nil {
		raw := window.String()
		d.MaExpTimeRaw = &raw
		d.WindowStatus, d.WindowReason = "invalid", "window_outside_reviewed_bounds"
		if window.IsUint64() {
			n := window.Uint64()
			d.WindowSeconds = &n
			if n >= 300 && n <= 86400 {
				d.WindowStatus, d.WindowReason = "valid", ""
			}
		}
	}
	oracle, read := s.boldPriceDiagnosticUint(ctx, header.Number, "price_oracle(0)", "price_oracle", big.NewInt(0))
	d.Reads = append(d.Reads, read)
	if oracle != nil {
		raw := oracle.String()
		d.PriceOracleRaw = &raw
		d.OracleStatus = "non_positive"
		if oracle.Sign() > 0 {
			d.OracleStatus = "positive"
		}
	}
	decoded := 0
	for _, read := range d.Reads {
		if read.Status == "available" {
			decoded++
		}
	}
	if decoded == 3 {
		d.Status = "complete"
	} else if decoded > 0 {
		d.Status = "partial"
	}
	return d
}

// Mirrors the existing prices.curveEMA clock policy without changing it.
// Keep the full lower 128-bit value before checking uint64: never truncate it.
func decodeBOLDPriceClock(d *dto.BOLDPriceDiagnostic, packed *big.Int) {
	raw := packed.String()
	d.MaLastTimeRaw = &raw
	mask := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
	priceTime := new(big.Int).And(new(big.Int).Set(packed), mask)
	lower := priceTime.String()
	d.PriceTimestampRaw = &lower
	upper := new(big.Int).Rsh(new(big.Int).Set(packed), 128).String()
	d.Upper128BitsRaw = &upper
	d.ClockStatus, d.Reason = "rejected", "timestamp_out_of_range"
	if !priceTime.IsUint64() {
		return
	}
	n := priceTime.Uint64()
	d.ObservationTimestamp = &n
	if n == 0 {
		d.Reason = "timestamp_zero"
		return
	}
	if n > d.BlockTimestamp {
		d.Reason = "timestamp_in_future"
		return
	}
	age := d.BlockTimestamp - n
	d.AgeSeconds = &age
	if age >= d.MaxAgeSeconds {
		d.Reason = "observation_too_old"
		return
	}
	d.ClockStatus, d.Reason = "accepted", ""
}

func (s *StakeDAOService) boldPriceDiagnosticUint(ctx context.Context, block *big.Int, label, method string, args ...any) (*big.Int, dto.BOLDPriceRead) {
	read := dto.BOLDPriceRead{Method: label, Status: "unavailable"}
	if ctx.Err() != nil {
		read.Reason = "diagnostic_budget_exceeded"
		return nil, read
	}
	data, err := boldPriceDiagnosticMethods.Pack(method, args...)
	if err != nil {
		read.Reason = "diagnostic_abi_invalid"
		return nil, read
	}
	raw, err := s.client.CallContract(ctx, ethereum.CallMsg{To: &boldYieldAsset, Data: data}, block)
	if err != nil {
		var httpErr rpc.HTTPError
		var rpcErr rpc.Error
		var netErr net.Error
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			read.Reason = "rpc_timeout"
		case errors.Is(err, context.Canceled):
			read.Reason = "canceled"
		case errors.As(err, &httpErr):
			read.Reason, read.HTTPStatus = "rpc_http_error", httpErr.StatusCode
		case errors.As(err, &rpcErr):
			code := rpcErr.ErrorCode()
			read.RPCCode = &code
			read.Reason = "rpc_error"
			if code == 3 {
				read.Reason = "contract_revert"
			}
		case errors.As(err, &netErr):
			read.Reason = "rpc_transport_error"
		default:
			read.Reason = "rpc_read_failed"
		}
		return nil, read
	}
	values, err := boldPriceDiagnosticMethods.Unpack(method, raw)
	if err != nil || len(values) != 1 {
		read.Reason = "invalid_abi_data"
		return nil, read
	}
	n, ok := values[0].(*big.Int)
	if !ok || n == nil || n.Sign() < 0 || n.BitLen() > 256 {
		read.Reason = "invalid_unsigned_value"
		return nil, read
	}
	read.Status = "available"
	return new(big.Int).Set(n), read
}
