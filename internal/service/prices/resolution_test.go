package prices

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
)

func TestBoldLPResolutionReportsDependencyFailureAndCacheHit(t *testing.T) {
	for _, stale := range []bool{false, true} {
		s, f, snapshot, tokens := pinnedOracleFixture(t)
		lp := tokens[5]
		if stale {
			f.emaTimes[lp] = new(big.Int).SetUint64(f.timestamp - 7200)
		}
		var final Resolution
		snapshot.Observe = func(info Resolution) { final = info }
		err := s.EnsurePricesAt(context.Background(), 1, []common.Address{lp}, snapshot)
		if final.Token != lp || final.Route != "curve_ng_nav" || final.BlockNumber != snapshot.Block {
			t.Fatalf("missing root context: %+v", final)
		}
		if stale {
			if err == nil || final.Status != "failed" || final.Reason != "ema_observation_invalid_or_stale" || final.Contract != lp || final.Method != "ma_last_time" {
				t.Fatalf("BOLD dependency failure lost: %+v err=%v", final, err)
			}
		} else {
			if err != nil || final.Status != "available" {
				t.Fatalf("valid NAV unavailable: %+v %v", final, err)
			}
			f.fail = "provider must not be used for a cache hit"
			if err := s.EnsurePricesAt(context.Background(), 1, []common.Address{lp}, snapshot); err != nil || final.Status != "cache_hit" {
				t.Fatalf("cache hit was not identified: %+v %v", final, err)
			}
		}
	}
}

func TestResolutionDistinguishesInterruptedFromNeverStarted(t *testing.T) {
	s, _, _, snapshot := newContractPriceFixture(t)
	var mu sync.Mutex
	seen := map[common.Address]Resolution{}
	snapshot.Observe = func(info Resolution) { mu.Lock(); defer mu.Unlock(); seen[info.Token] = info }
	snapshot.Caller = contractCallerFunc(func(ctx context.Context, _ ethereum.CallMsg, _ *big.Int) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	first, second := priceAddress(1), priceAddress(2)
	if err := s.EnsurePricesAt(ctx, 1, []common.Address{first, second}, snapshot); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if seen[first].Status != "interrupted" || seen[first].Reason != "deadline_exceeded" {
		t.Fatalf("interrupted root lost: %+v", seen)
	}
	if _, ok := seen[second]; ok {
		t.Fatalf("unscheduled root claimed it ran: %+v", seen)
	}
}

func TestSafeResolutionNeverExportsProviderText(t *testing.T) {
	err := rpc.HTTPError{StatusCode: 402, Status: "secret-url", Body: []byte("api-key")}
	info := safeResolutionFailure(err, priceAddress(1), "getFeed")
	encoded, _ := json.Marshal(info)
	if info.HTTPStatus != 402 || info.Reason != "rpc_http_error" || strings.Contains(string(encoded), "secret") || strings.Contains(string(encoded), "api-key") {
		t.Fatalf("unsafe failure: %s", encoded)
	}
}
