package stakedao

import (
	"context"
	"math"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"
)

type liquidityStateFixture struct {
	*historicalWeETHFixture
	block uint64
	delta *big.Int
}

func (f *liquidityStateFixture) CallContract(ctx context.Context, c ethereum.CallMsg, b *big.Int) ([]byte, error) {
	raw, err := f.historicalWeETHFixture.CallContract(ctx, c, b)
	if err != nil || b.Uint64() < f.block {
		return raw, err
	}
	aggregate, _ := abi.JSON(strings.NewReader(stakeDAOMulticallABI))
	inputs, _ := aggregate.Methods["aggregate3"].Inputs.Unpack(c.Data[4:])
	calls := *abi.ConvertType(inputs[0], new([]multicallInput)).(*[]multicallInput)
	decoded, _ := aggregate.Methods["aggregate3"].Outputs.Unpack(raw)
	out := *abi.ConvertType(decoded[0], new([]multicallOutput)).(*[]multicallOutput)
	pool, _ := abi.JSON(strings.NewReader(weETHFeeABI))
	supply := new(big.Int).Add(new(big.Int).Mul(big.NewInt(100), big.NewInt(1000000000000000000)), f.delta)
	for i, sub := range calls {
		m, e := pool.MethodById(sub.CallData[:4])
		if e != nil {
			continue
		}
		if m.Name == "totalSupply" || m.Name == "balances" {
			out[i].ReturnData, e = m.Outputs.Pack(supply)
			if e != nil {
				return nil, e
			}
		}
	}
	return aggregate.Methods["aggregate3"].Outputs.Pack(out)
}

func lpBurnLog(block uint64, index uint, hash common.Hash, amount int64) types.Log {
	value := new(big.Int).Mul(big.NewInt(amount), big.NewInt(1000000000000000000))
	return types.Log{Address: weETHFeePool, BlockNumber: block, BlockHash: hash, TxHash: common.HexToHash("0x333"), Index: index, Topics: []common.Hash{weETHLPTransfer, common.HexToHash("0x44"), {}}, Data: value.FillBytes(make([]byte, 32))}
}

func TestWeETHLiquidityJumpUsesExactLPOrderInsideOneBlock(t *testing.T) {
	s, f, end, pool := newHistoricalWeETHFixture(t)
	b := f.latest - 3600
	h, _ := f.HeaderByNumber(context.Background(), new(big.Int).SetUint64(b))
	burn := lpBurnLog(b, 1, h.Hash(), 10)
	after := f.logs[0]
	after.Index = 2
	after.TxHash = common.HexToHash("0x444")
	f.logs = append(f.logs, burn, after)
	s.client = &liquidityStateFixture{f, b, new(big.Int).Neg(new(big.Int).Mul(big.NewInt(10), big.NewInt(1000000000000000000)))}
	s.addWeETHFeeEstimate(context.Background(), end, 1, &pool)
	x := pool.Diagnostics.WeETHFees.Historical
	if x.Status != "estimate_available" || x.Liquidity == nil || x.Liquidity.Status != "verified" || len(x.Liquidity.Events) != 1 || len(x.Liquidity.BlockStates) != 1 {
		t.Fatalf("liquidity lookup/replay failed: %+v", x)
	}
	e := x.Liquidity.Events[0]
	state := x.Liquidity.BlockStates[0]
	if e.Kind != "burn" || e.BlockNumber != b || e.TransactionHash != burn.TxHash || e.LogIndex != 1 || e.LPAmount != "10" || e.SupplyBefore != "100" || e.SupplyAfter != "90" || state.CapitalBeforeBlockETH != "300" || state.CapitalAfterBlockETH != "270" || state.BlockCapitalDeltaETH != "-30" {
		t.Fatalf("exact event/block evidence lost: %+v %+v", e, state)
	}
	// Each 1-net-weETH swap earns 1/999 ETH in fees. One happened before
	// the burn with capital 300, the second after it with capital 270.
	want := (1.0/299700 + 1.0/269730) * 36500
	if x.EstimatedAPR == nil || math.Abs(*x.EstimatedAPR-want) > 1e-12 {
		t.Fatalf("capital jump smeared across swaps: got %v want %v", x.EstimatedAPR, want)
	}
	before := len(f.scans)
	s.addWeETHFeeEstimate(context.Background(), end, 1, &pool)
	if pool.Diagnostics.WeETHFees.Historical.Liquidity.Source != "memory" || len(f.scans) != before+5 {
		t.Fatal("verified liquidity window fetched again instead of using cache")
	}
}

func TestWeETHLiquidityRejectsMissingEventsAndConflictingTransfer(t *testing.T) {
	s, f, end, pool := newHistoricalWeETHFixture(t)
	b := f.latest - 3600
	s.client = &liquidityStateFixture{f, b, new(big.Int).Neg(new(big.Int).Mul(big.NewInt(10), big.NewInt(1000000000000000000)))}
	s.addWeETHFeeEstimate(context.Background(), end, 1, &pool)
	x := pool.Diagnostics.WeETHFees.Historical
	if x.Status != "unavailable" || x.EstimatedAPR != nil || len(x.Reasons) != 1 || x.Reasons[0] != "lp_supply_reconciliation_failed" {
		t.Fatalf("missing burn turned into valid yield: %+v", x)
	}
	l := lpBurnLog(100, 1, common.HexToHash("0x11"), 10)
	other := l
	other.TxHash = common.HexToHash("0x99")
	if _, err := decodeWeETHLPEvents([]types.Log{l, other}, 90, 110); err == nil {
		t.Fatal("conflicting LP transfer accepted")
	}
	l.Topics[2] = common.HexToHash("0x55")
	if events, err := decodeWeETHLPEvents([]types.Log{l}, 90, 110); err != nil || len(events) != 0 {
		t.Fatal("ordinary LP transfer changed total supply")
	}
}

func TestLPTransferStorageUsesTagged128BytePayloadWithoutChangingSwapRows(t *testing.T) {
	l := lpBurnLog(100, 1, common.HexToHash("0x11"), 10)
	key := SwapKey{ChainID: 1, Platform: "stakedao", Pool: weETHFeePool, Event: weETHLPTransfer}
	data, err := EncodeStoredPoolEvent(key, l)
	if err != nil || len(data) != 128 {
		t.Fatal("LP encoding does not fit existing schema", err)
	}
	topics, payload, err := DecodeStoredPoolEvent(key, l.Topics[1][12:], data)
	if err != nil || topics[2] != l.Topics[2] || new(big.Int).SetBytes(payload).Cmp(new(big.Int).SetBytes(l.Data)) != 0 {
		t.Fatal("LP encoding round trip failed", err)
	}
	data[64] ^= 1
	if _, _, err := DecodeStoredPoolEvent(key, l.Topics[1][12:], data); err == nil {
		t.Fatal("corrupt version tag accepted")
	}
	// The replay rejects unaccounted supply changes instead of interpolating TVL.
	points := []weETHHistoricalPoint{{header: &types.Header{Number: big.NewInt(1), Time: 1}, ref: weETHFeeReference{capital: decimal.NewFromInt(100), fee: decimal.RequireFromString("0.001"), admin: decimal.RequireFromString("0.5"), rates: [2]decimal.Decimal{decimal.NewFromInt(1), decimal.NewFromInt(1)}, lpSupply: big.NewInt(100)}}, {header: &types.Header{Number: big.NewInt(2), Time: 2}, ref: weETHFeeReference{capital: decimal.NewFromInt(90), fee: decimal.RequireFromString("0.001"), admin: decimal.RequireFromString("0.5"), rates: [2]decimal.Decimal{decimal.NewFromInt(1), decimal.NewFromInt(1)}, lpSupply: big.NewInt(90)}}}
	if _, _, err := historicalWeETHFeeReturn(points, nil); err == nil {
		t.Fatal("unexplained supply loss accepted")
	}
}
