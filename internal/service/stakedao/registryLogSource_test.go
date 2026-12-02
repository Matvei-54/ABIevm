package stakedao

import (
	"context"
	"errors"
	"math/big"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

type registrySourceFixture struct {
	*fixtureRPC
	finalized          uint64
	wrongChain         bool
	mismatch           bool
	mismatchAfterQuery bool
	queried            atomic.Bool
}

func (f *registrySourceFixture) ChainID(context.Context) (*big.Int, error) {
	if f.wrongChain {
		return big.NewInt(137), nil
	}
	return big.NewInt(1), nil
}

func (f *registrySourceFixture) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if n.Int64() == int64(rpc.FinalizedBlockNumber) {
		n = new(big.Int).SetUint64(f.finalized)
	}
	h, err := f.fixtureRPC.HeaderByNumber(ctx, n)
	if err == nil && (f.mismatch || f.mismatchAfterQuery && f.queried.Load()) {
		h.Extra = []byte("other history")
	}
	return h, err
}

func (f *registrySourceFixture) FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	f.queried.Store(true)
	return f.fixtureRPC.FilterLogs(ctx, q)
}

func splitRegistryFixture(t *testing.T) (*StakeDAOService, *registrySourceFixture, *registrySourceFixture, *memoryRegistry) {
	t.Helper()
	s, p := newPoolFixture(t)
	_, l := newPoolFixture(t)
	primary := &registrySourceFixture{fixtureRPC: p, finalized: 4400}
	logs := &registrySourceFixture{fixtureRPC: l, finalized: 4400}
	// The state provider rejects logs, just as in the reported HTTP 400. The
	// logs provider has the same headers, but no contract reads should reach it.
	p.filterFailure = rpc.HTTPError{StatusCode: 400, Body: []byte("private-api-key")}
	l.logs = l.logs[:1]
	entry := l.logs[0]
	l.logs = append(l.logs, registration(t, l.controller, common.BytesToAddress(entry.Topics[1].Bytes()), common.BytesToAddress(entry.Topics[2].Bytes()), common.BytesToAddress(entry.Topics[3].Bytes()), 4490, 0))
	for i := range l.logs {
		h, err := primary.HeaderByNumber(context.Background(), new(big.Int).SetUint64(l.logs[i].BlockNumber))
		if err != nil {
			t.Fatal(err)
		}
		l.logs[i].BlockHash = h.Hash()
		l.logs[i].TxHash = common.BigToHash(new(big.Int).SetUint64(l.logs[i].BlockNumber))
	}
	config := s.networks["ethereum"]
	config.rpcURL, config.logsRPCURL = "primary", "configured-logs"
	s.networks["ethereum"] = config
	s.dial = func(_ context.Context, endpoint string) (stakeDAORPC, error) {
		switch endpoint {
		case "primary":
			return primary, nil
		case "configured-logs":
			return logs, nil
		default:
			t.Fatal("unexpected RPC source")
			return nil, nil
		}
	}
	store := &memoryRegistry{}
	s.registry = NewRegistryService(store)
	return s, primary, logs, store
}

func TestFullRegistryRoutesEventsToLogsRPCAndResumesWithoutRescanning(t *testing.T) {
	t.Setenv("STAKEDAO_DISCOVERY_WORKERS", "1")
	s, primary, logs, store := splitRegistryFixture(t)
	for request := 0; request < 2; request++ {
		before := len(logs.queries)
		result, err := s.GetPools(context.Background(), "ethereum")
		if err != nil || len(result.Pools) != 1 || result.BlockNumber != 4500 {
			t.Fatalf("full registry request failed: result=%+v err=%v", result, err)
		}
		if store.cursor.Last == nil || store.cursor.Last.Block != 4400 || len(store.events) != 1 {
			t.Fatal("finalized cursor/tail persistence changed")
		}
		if request == 1 && (len(logs.queries) != before+1 || logs.queries[before].FromBlock.Uint64() != 4401) {
			t.Fatal("cached finalized ranges were fetched again")
		}
		if len(primary.queries) != 0 || len(logs.callBlocks) != 0 || len(primary.callBlocks) == 0 || !logs.closed || !primary.closed {
			t.Fatal("incorrect event/state routing or leaked RPC connection")
		}
	}
}

func TestRegistryLogsRejectWrongChainAndChangedEmptyRangeBeforeSaving(t *testing.T) {
	t.Setenv("STAKEDAO_DISCOVERY_WORKERS", "1")
	for _, mode := range []string{"chain", "snapshot", "empty_range", "dial", "logs_error"} {
		t.Run(mode, func(t *testing.T) {
			s, primary, logs, store := splitRegistryFixture(t)
			switch mode {
			case "chain":
				logs.wrongChain = true
			case "snapshot":
				logs.mismatch = true
			case "empty_range":
				logs.logs = nil
				logs.mismatchAfterQuery = true
			case "dial":
				s.dial = func(_ context.Context, endpoint string) (stakeDAORPC, error) {
					if endpoint == "primary" {
						return primary, nil
					}
					return nil, context.DeadlineExceeded
				}
			case "logs_error":
				logs.filterFailure = rpc.HTTPError{StatusCode: 400}
			}
			result, err := s.GetPools(context.Background(), "ethereum")
			if result != nil || !errors.Is(err, ErrRPCUnavailable) || store.cursor.Last != nil || len(store.events) != 0 || len(primary.queries) != 0 || !primary.closed {
				t.Fatalf("failed source advanced the registry or fell back silently: %v", err)
			}
			if mode == "dial" {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("cancellation/timeout classification lost")
				}
			} else if !logs.closed {
				t.Fatal("failed secondary client leaked")
			}
			if mode == "logs_error" {
				var httpErr rpc.HTTPError
				if !errors.As(err, &httpErr) || httpErr.StatusCode != 400 {
					t.Fatal("RPC status lost from safe progress diagnostics")
				}
			}
		})
	}
}

func TestGaugeDiagnosticsDoNotOpenRegistryLogSource(t *testing.T) {
	s, primary, logs, store := splitRegistryFixture(t)
	gauge := common.HexToAddress("0xaa")
	result, err := s.GetGaugeDiagnosticsAt(context.Background(), "ethereum", []common.Address{gauge}, DiagnosticOptions{})
	if err != nil || len(result.Pools) != 1 || logs.closed || logs.headerReads != 0 || len(logs.queries) != 0 || store.cursor.Last != nil || !primary.closed {
		t.Fatalf("bounded gauge selection unexpectedly used registry/logs source: %v", err)
	}
}

func TestUnconfiguredRegistryLogSourceReusesPrimary(t *testing.T) {
	s, primary := newPoolFixture(t)
	s.client = primary
	s.dial = func(context.Context, string) (stakeDAORPC, error) {
		t.Fatal("unconfigured logs RPC dialed")
		return nil, nil
	}
	reader, closeLogs, err := s.openRegistryLogSource(context.Background(), nil)
	if err != nil || reader != primary {
		t.Fatal("default source changed")
	}
	closeLogs()
	if primary.closed {
		t.Fatal("primary closed by optional source")
	}
}
