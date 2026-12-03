package stakedao

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"sort"

	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/shopspring/decimal"
)

// CurveStableSwapNG emits standard LP Transfer logs on mint/burn inside its
// non-reentrant liquidity operations. Ordinary LP transfers do not change TVL.
var weETHLPTransfer = crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))

var lpTransferStorageTag = crypto.Keccak256Hash([]byte("stakedao.weeth.lp-transfer.v1"))
var errLiquidityBudget = errors.New("liquidity_history_rpc_budget_insufficient")

func validateStoredLPTransfer(key SwapKey, l types.Log, from, to uint64) error {
	if key.ChainID != 1 || key.Pool != weETHFeePool || from == 0 || from > to || to > math.MaxInt64 || l.BlockNumber < from || l.BlockNumber > to || uint64(l.Index) > math.MaxInt64 || uint64(l.TxIndex) > math.MaxInt64 {
		return errors.New("invalid_lp_transfer_coordinates")
	}
	_, err := decodeWeETHLPEvents([]types.Log{l}, from-1, to)
	return err
}

// Existing swap_events has a fixed 128-byte payload. Transfer streams use a
// version-tagged encoding in their own event_topic namespace; no DDL or change
// to TokenExchange rows is needed. The sender stays in buyer_address.
func EncodeStoredPoolEvent(key SwapKey, l types.Log) ([]byte, error) {
	if err := ValidateStoredSwap(key, l, l.BlockNumber, l.BlockNumber); err != nil {
		return nil, err
	}
	if key.Event != weETHLPTransfer {
		return append([]byte(nil), l.Data...), nil
	}
	data := make([]byte, 128)
	copy(data[:32], l.Topics[2][:])
	copy(data[32:64], l.Data)
	copy(data[64:96], lpTransferStorageTag[:])
	return data, nil
}
func DecodeStoredPoolEvent(key SwapKey, buyer, data []byte) ([]common.Hash, []byte, error) {
	if len(buyer) != 20 || len(data) != 128 {
		return nil, nil, errors.New("invalid_stored_pool_event")
	}
	if key.Event != weETHLPTransfer {
		return []common.Hash{key.Event, common.BytesToHash(buyer)}, append([]byte(nil), data...), nil
	}
	if key.ChainID != 1 || key.Pool != weETHFeePool || !bytes.Equal(data[64:96], lpTransferStorageTag[:]) || !bytes.Equal(data[96:], make([]byte, 32)) || !bytes.Equal(data[:12], make([]byte, 12)) {
		return nil, nil, errors.New("invalid_stored_lp_transfer_encoding")
	}
	return []common.Hash{key.Event, common.BytesToHash(buyer), common.BytesToHash(data[:32])}, append([]byte(nil), data[32:64]...), nil
}

type liquidityReservedRPC struct {
	stakeDAORPC
	owner   stakeDAORPC
	reserve int
}

func (c *liquidityReservedRPC) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if !availableSampleRPC(c.owner, c.reserve+1) {
		return nil, errLiquidityBudget
	}
	return c.stakeDAORPC.HeaderByNumber(ctx, n)
}
func (c *liquidityReservedRPC) FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	if !availableSampleRPC(c.owner, c.reserve+1) {
		return nil, errLiquidityBudget
	}
	return c.stakeDAORPC.FilterLogs(ctx, q)
}

type weETHLiquidityKey struct{ start, end common.Hash }
type weETHLPEvent struct {
	log      types.Log
	delta    *big.Int
	provider common.Address
}

func availableSampleRPC(client stakeDAORPC, required int) bool {
	if c, ok := client.(*sampleRPC); ok {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.remaining >= required
	}
	return true
}

func decodeWeETHLPEvents(logs []types.Log, from, to uint64) ([]weETHLPEvent, error) {
	seen := make(map[[2]uint64]types.Log)
	var result []weETHLPEvent
	for _, l := range logs {
		if l.Address != weETHFeePool || l.Removed || l.BlockNumber <= from || l.BlockNumber > to || l.TxHash == (common.Hash{}) || l.BlockHash == (common.Hash{}) || len(l.Topics) != 3 || l.Topics[0] != weETHLPTransfer || len(l.Data) != 32 || new(big.Int).SetBytes(l.Topics[1][:12]).Sign() != 0 || new(big.Int).SetBytes(l.Topics[2][:12]).Sign() != 0 {
			return nil, errors.New("invalid_lp_transfer_history")
		}
		key := [2]uint64{l.BlockNumber, uint64(l.Index)}
		if old, ok := seen[key]; ok {
			a, _ := json.Marshal(old)
			b, _ := json.Marshal(l)
			if string(a) != string(b) {
				return nil, errors.New("conflicting_lp_transfer_history")
			}
			continue
		}
		seen[key] = l
		mint, burn := l.Topics[1] == (common.Hash{}), l.Topics[2] == (common.Hash{})
		amount := new(big.Int).SetBytes(l.Data)
		if amount.Sign() == 0 {
			continue
		}
		if mint && burn {
			return nil, errors.New("invalid_lp_mint_burn")
		}
		if !mint && !burn {
			continue
		}
		provider := common.BytesToAddress(l.Topics[2].Bytes())
		if burn {
			amount.Neg(amount)
			provider = common.BytesToAddress(l.Topics[1].Bytes())
		}
		result = append(result, weETHLPEvent{l, amount, provider})
	}
	sort.Slice(result, func(i, j int) bool { return poolLogBefore(result[i].log, result[j].log) })
	if len(result) > 128 {
		return nil, errors.New("lp_liquidity_event_limit")
	}
	return result, nil
}

func poolLogBefore(a, b types.Log) bool {
	if a.BlockNumber != b.BlockNumber {
		return a.BlockNumber < b.BlockNumber
	}
	return a.Index < b.Index
}

// Cache the downloaded, format-validated mint/burn logs. Every calculation
// still reconciles their headers and the full supply path against state reads.
func (s *StakeDAOService) weETHLiquidityEvents(ctx context.Context, source stakeDAORPC, start, end *types.Header, reserve int, report *dto.WeETHLiquidityHistory) ([]weETHLPEvent, error) {
	if s.registry != nil {
		guard := &liquidityReservedRPC{source, s.client, reserve}
		logs, stats, err := s.registry.SyncSwapEvents(ctx, guard, SwapKey{ChainID: s.chainID, Platform: "stakedao", Pool: weETHFeePool, Event: weETHLPTransfer}, start.Number.Uint64()+1, end.Number.Uint64())
		report.Storage = &stats
		report.Source = stats.Backend
		report.RangesRead = stats.RPCRangesRead
		if err != nil {
			return nil, err
		}
		return decodeWeETHLPEvents(logs, start.Number.Uint64(), end.Number.Uint64())
	}
	key := weETHLiquidityKey{start.Hash(), end.Hash()}
	var raw []byte
	if s.trading != nil {
		s.trading.mu.Lock()
		raw = s.trading.weETHLiquidity[key]
		s.trading.mu.Unlock()
	}
	var logs []types.Log
	if raw != nil {
		if json.Unmarshal(raw, &logs) != nil {
			return nil, errors.New("invalid_cached_liquidity_history")
		}
		report.Source = "memory"
	} else {
		ranges := int((end.Number.Uint64()-start.Number.Uint64()-1)/1500 + 1)
		if !availableSampleRPC(s.client, ranges+reserve) {
			return nil, errors.New("liquidity_history_rpc_budget_insufficient")
		}
		var err error
		logs, report.RangesRead, err = readSwapLogs(ctx, source, weETHFeePool, start.Number.Uint64()+1, end.Number.Uint64(), weETHLPTransfer)
		if err != nil {
			return nil, err
		}
		report.Source = "rpc"
	}
	events, err := decodeWeETHLPEvents(logs, start.Number.Uint64(), end.Number.Uint64())
	if err != nil {
		return nil, err
	}
	if raw == nil && s.trading != nil {
		filtered := make([]types.Log, 0, len(events))
		for _, e := range events {
			filtered = append(filtered, e.log)
		}
		data, e := json.Marshal(filtered)
		if e == nil {
			s.trading.mu.Lock()
			if s.trading.weETHLiquidity == nil {
				s.trading.weETHLiquidity = make(map[weETHLiquidityKey][]byte)
			}
			if _, exists := s.trading.weETHLiquidity[key]; !exists {
				if len(s.trading.weETHLiquidityOrder) >= 8 {
					delete(s.trading.weETHLiquidity, s.trading.weETHLiquidityOrder[0])
					s.trading.weETHLiquidityOrder = s.trading.weETHLiquidityOrder[1:]
				}
				s.trading.weETHLiquidityOrder = append(s.trading.weETHLiquidityOrder, key)
			}
			s.trading.weETHLiquidity[key] = data
			s.trading.mu.Unlock()
		}
	}
	return events, nil
}

func (s *StakeDAOService) addWeETHLiquidityPoints(ctx context.Context, source stakeDAORPC, points []weETHHistoricalPoint, report *dto.WeETHLiquidityHistory) ([]weETHHistoricalPoint, []weETHLPEvent, error) {
	start, end := points[0].header, points[len(points)-1].header
	events, err := s.weETHLiquidityEvents(ctx, source, start, end, len(points)+4, report)
	if err != nil {
		return nil, nil, err
	}
	byBlock := make(map[uint64]weETHHistoricalPoint)
	for _, p := range points {
		byBlock[p.header.Number.Uint64()] = p
	}
	headers := make(map[uint64]*types.Header)
	supply := new(big.Int).Set(points[0].ref.lpSupply)
	volume := make(map[uint64]*big.Int)
	for _, event := range events {
		b := event.log.BlockNumber
		h := headers[b]
		if h == nil {
			if p, ok := byBlock[b]; ok {
				h = p.header
			} else {
				if !availableSampleRPC(s.client, len(points)+5) {
					return nil, nil, errors.New("liquidity_header_rpc_budget_insufficient")
				}
				h, err = s.client.HeaderByNumber(ctx, new(big.Int).SetUint64(b))
			}
			if err != nil || h == nil || h.Number == nil || !h.Number.IsUint64() || h.Number.Uint64() != b || h.Hash() != event.log.BlockHash || h.Time <= start.Time || h.Time > end.Time {
				if s.trading != nil {
					s.trading.mu.Lock()
					delete(s.trading.weETHLiquidity, weETHLiquidityKey{start.Hash(), end.Hash()})
					s.trading.mu.Unlock()
				}
				return nil, nil, errors.New("liquidity_block_hash_mismatch_or_unavailable")
			}
			headers[b] = h
		}
		if h.Hash() != event.log.BlockHash {
			return nil, nil, errors.New("conflicting_liquidity_block_hash")
		}
		before := new(big.Int).Set(supply)
		supply.Add(supply, event.delta)
		if supply.Sign() <= 0 {
			return nil, nil, errors.New("invalid_replayed_lp_supply")
		}
		kind := "mint"
		if event.delta.Sign() < 0 {
			kind = "burn"
		}
		report.Events = append(report.Events, dto.WeETHLiquidityEvent{Kind: kind, BlockNumber: b, BlockHash: h.Hash(), Timestamp: h.Time, TransactionHash: event.log.TxHash, TransactionIndex: event.log.TxIndex, LogIndex: event.log.Index, Provider: event.provider, LPAmount: decimal.NewFromBigInt(new(big.Int).Abs(event.delta), -18).String(), SupplyBefore: decimal.NewFromBigInt(before, -18).String(), SupplyAfter: decimal.NewFromBigInt(supply, -18).String()})
		if volume[b] == nil {
			volume[b] = new(big.Int)
		}
		volume[b].Add(volume[b], new(big.Int).Abs(event.delta))
	}
	// Anchor the two largest operation blocks on both sides. All operations,
	// including smaller ones and same-block swaps, use exact LP-supply replay.
	blocks := make([]uint64, 0, len(volume))
	for b := range volume {
		blocks = append(blocks, b)
	}
	sort.Slice(blocks, func(i, j int) bool {
		c := volume[blocks[i]].Cmp(volume[blocks[j]])
		if c == 0 {
			return blocks[i] < blocks[j]
		}
		return c > 0
	})
	for _, b := range blocks[:min(2, len(blocks))] {
		if !availableSampleRPC(s.client, len(byBlock)+12) {
			break
		}
		for _, n := range []uint64{b - 1, b} {
			if _, ok := byBlock[n]; ok {
				continue
			}
			h := headers[n]
			if h == nil {
				h, err = s.client.HeaderByNumber(ctx, new(big.Int).SetUint64(n))
			}
			if err != nil || h == nil || h.Number == nil || h.Number.Uint64() != n {
				return nil, nil, errors.New("liquidity_anchor_header_unavailable")
			}
			ref, e := s.weETHFeeReferenceAt(ctx, h)
			if e != nil {
				return nil, nil, e
			}
			byBlock[n] = weETHHistoricalPoint{h, ref}
		}
		before, after := byBlock[b-1].ref.capital, byBlock[b].ref.capital
		report.BlockStates = append(report.BlockStates, dto.WeETHLiquidityBlock{BlockNumber: b, CapitalBeforeBlockETH: before.String(), CapitalAfterBlockETH: after.String(), BlockCapitalDeltaETH: after.Sub(before).String()})
	}
	points = make([]weETHHistoricalPoint, 0, len(byBlock))
	for _, p := range byBlock {
		points = append(points, p)
	}
	sort.Slice(points, func(i, j int) bool { return points[i].header.Number.Cmp(points[j].header.Number) < 0 })
	return points, events, nil
}
