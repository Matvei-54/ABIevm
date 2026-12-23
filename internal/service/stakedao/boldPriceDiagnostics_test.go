package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"ABIevm/internal/service/prices"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/shopspring/decimal"
)

func TestBOLDPriceClockDecodingAndPolicyBoundaries(t *testing.T) {
	const stamp = uint64(1798033523)
	for _, tc := range []struct {
		name   string
		lower  *big.Int
		reason string
		age    *uint64
	}{
		{"zero", big.NewInt(0), "timestamp_zero", nil},
		{"future", new(big.Int).SetUint64(stamp + 1), "timestamp_in_future", nil},
		{"current", new(big.Int).SetUint64(stamp), "", boldTestAge(0)},
		{"fresh_boundary", new(big.Int).SetUint64(stamp - 7199), "", boldTestAge(7199)},
		{"expired_boundary", new(big.Int).SetUint64(stamp - 7200), "observation_too_old", boldTestAge(7200)},
		{"expired", new(big.Int).SetUint64(stamp - 7201), "observation_too_old", boldTestAge(7201)},
		{"no_uint64_truncation", new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 90), new(big.Int).SetUint64(stamp)), "timestamp_out_of_range", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The upper half is intentionally later than the block: it must not
			// be used as the price timestamp or corrupt the lower half.
			upper := new(big.Int).SetUint64(stamp + 100000)
			packed := new(big.Int).Or(new(big.Int).Lsh(upper, 128), tc.lower)
			original := packed.String()
			d := &dto.BOLDPriceDiagnostic{BlockTimestamp: stamp, MaxAgeSeconds: 7200}
			decodeBOLDPriceClock(d, packed)
			if d.Reason != tc.reason || *d.MaLastTimeRaw != original || *d.PriceTimestampRaw != tc.lower.String() || *d.Upper128BitsRaw != upper.String() || packed.String() != original {
				t.Fatalf("incorrect unpacking: %+v", d)
			}
			if (tc.age == nil) != (d.AgeSeconds == nil) || tc.age != nil && *tc.age != *d.AgeSeconds {
				t.Fatalf("invalid age or unsigned underflow: %+v", d)
			}
			if tc.reason == "" && d.ClockStatus != "accepted" || tc.reason != "" && d.ClockStatus != "rejected" {
				t.Fatalf("clock verdict hidden: %+v", d)
			}
		})
	}
}

func boldTestAge(n uint64) *uint64 { return &n }

type boldDiagnosticTestRPC struct {
	stakeDAORPC
	packed, window, oracle *big.Int
	calls                  []string
	blocks                 []uint64
	errors                 map[string]error
	malformed              string
	wait                   bool
	onRead                 func(string)
}

func (c *boldDiagnosticTestRPC) CallContract(ctx context.Context, call ethereum.CallMsg, block *big.Int) ([]byte, error) {
	if call.To != nil && *call.To == boldYieldAsset && len(call.Data) >= 4 {
		method, err := boldPriceDiagnosticMethods.MethodById(call.Data[:4])
		if err == nil {
			c.calls = append(c.calls, method.Name)
			c.blocks = append(c.blocks, block.Uint64())
			if c.onRead != nil {
				c.onRead(method.Name)
			}
			if c.wait {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if err := c.errors[method.Name]; err != nil {
				return nil, err
			}
			if c.malformed == method.Name {
				return []byte{1}, nil
			}
			n := c.packed
			if method.Name == "ma_exp_time" {
				n = c.window
			}
			if method.Name == "price_oracle" {
				args, err := method.Inputs.Unpack(call.Data[4:])
				if err != nil || len(args) != 1 || args[0].(*big.Int).Sign() != 0 {
					return nil, errors.New("oracle index must be zero")
				}
				n = c.oracle
			}
			return method.Outputs.Pack(n)
		}
	}
	return c.stakeDAORPC.CallContract(ctx, call, block)
}

func boldDiagnosticTestClient(stamp uint64) *boldDiagnosticTestRPC {
	return &boldDiagnosticTestRPC{packed: new(big.Int).Or(new(big.Int).Lsh(new(big.Int).SetUint64(stamp-1), 128), new(big.Int).SetUint64(stamp-8000)),
		window: big.NewInt(866), oracle: big.NewInt(1001000000000000000), errors: make(map[string]error)}
}

func TestBOLDPriceDiagnosticReadsAllGettersEvenForRejectedClock(t *testing.T) {
	const stamp = uint64(1798033523)
	c := boldDiagnosticTestClient(stamp)
	s := &StakeDAOService{chainID: 1, client: c}
	h := &types.Header{Number: big.NewInt(26693471), Time: stamp}
	d := s.readBOLDPriceDiagnostic(context.Background(), h)
	if d.Status != "complete" || d.ClockStatus != "rejected" || d.Reason != "observation_too_old" || *d.AgeSeconds != 8000 || d.MaxAgeSeconds != 7200 || *d.WindowSeconds != 866 || d.WindowStatus != "valid" || d.OracleStatus != "positive" || *d.PriceOracleRaw != c.oracle.String() || d.BlockHash != h.Hash() {
		t.Fatalf("incomplete or misleading diagnosis: %+v", d)
	}
	if len(c.calls) != 3 {
		t.Fatal("unexpected number of extra reads", c.calls)
	}
	for _, block := range c.blocks {
		if block != 26693471 {
			t.Fatal("diagnosis used another block")
		}
	}
	encoded, _ := json.Marshal(d)
	if !strings.Contains(string(encoded), `"maLastTimeRaw":"`) || !strings.Contains(string(encoded), `"priceOracleRaw":"`) {
		t.Fatal("uint256 values are not exact JSON strings", string(encoded))
	}
}

func TestBOLDPriceDiagnosticPartialReadsAndErrorRedaction(t *testing.T) {
	const stamp = uint64(1798033523)
	c := boldDiagnosticTestClient(stamp)
	c.errors["ma_last_time"] = rpc.HTTPError{StatusCode: 429, Body: []byte("https://rpc.invalid/PRIVATE_KEY")}
	c.window, c.oracle = big.NewInt(299), big.NewInt(0)
	s := &StakeDAOService{client: c}
	d := s.readBOLDPriceDiagnostic(context.Background(), &types.Header{Number: big.NewInt(5), Time: stamp})
	if d.Status != "partial" || d.ClockStatus != "unavailable" || d.Reason != "ma_last_time_unavailable" || d.MaLastTimeRaw != nil || d.WindowStatus != "invalid" || d.OracleStatus != "non_positive" || d.Reads[0].HTTPStatus != 429 {
		t.Fatalf("partial getter failures hidden: %+v", d)
	}
	encoded, _ := json.Marshal(d)
	if strings.Contains(string(encoded), "PRIVATE_KEY") || strings.Contains(string(encoded), "rpc.invalid") {
		t.Fatal("provider URL leaked into diagnostic")
	}
	delete(c.errors, "ma_last_time")
	c.malformed = "ma_last_time"
	d = s.readBOLDPriceDiagnostic(context.Background(), &types.Header{Number: big.NewInt(5), Time: stamp})
	if d.Reads[0].Reason != "invalid_abi_data" || d.ObservationTimestamp != nil {
		t.Fatalf("malformed ABI interpreted as timestamp: %+v", d)
	}
}

func TestBOLDPriceDiagnosticBudgetDoesNotStartRemainingReads(t *testing.T) {
	c := boldDiagnosticTestClient(1798033523)
	c.wait = true
	s := &StakeDAOService{client: c}
	parent := context.Background()
	ctx, cancel := context.WithTimeout(parent, 10*time.Millisecond)
	defer cancel()
	d := s.readBOLDPriceDiagnostic(ctx, &types.Header{Number: big.NewInt(5), Time: 1798033523})
	if parent.Err() != nil || d.Status != "unavailable" || len(c.calls) != 1 || len(d.Reads) != 3 || d.Reads[0].Reason != "rpc_timeout" || d.Reads[1].Reason != "diagnostic_budget_exceeded" {
		t.Fatalf("diagnostic ignored its separate cutoff: %+v", d)
	}
}

type boldClockRejectSource struct{}

func (boldClockRejectSource) Fetch(context.Context, int64, []common.Address) (map[common.Address]prices.Quote, error) {
	panic("no snapshot")
}
func (boldClockRejectSource) FetchAt(_ context.Context, _ int64, tokens []common.Address, snapshot prices.Snapshot) (map[common.Address]prices.Quote, error) {
	result := make(map[common.Address]prices.Quote)
	for _, token := range tokens {
		info := prices.Resolution{Token: token, BlockNumber: snapshot.Block, Status: "available"}
		if token == boldYieldAsset || token == boldRouteToken {
			info.Status, info.Reason, info.Contract, info.Method = "failed", boldClockRouteRejection, boldYieldAsset, "ma_last_time"
		} else {
			result[token] = prices.Quote{USD: decimal.NewFromInt(3), UpdatedAt: time.Unix(int64(snapshot.Timestamp), 0), BlockNumber: snapshot.Block, Source: "fixture"}
		}
		snapshot.Observe(info)
	}
	return result, nil
}

func prepareBOLDPriceDiagnosticFixture(t *testing.T) (*StakeDAOService, *calculation, *boldDiagnosticTestRPC, string) {
	t.Helper()
	s, f := newPoolFixture(t)
	f.headerTime, f.fullPrimary = uint64(time.Now().Truncate(time.Second).Unix()), true
	f.vaults[boldRouteGauge], f.assets[boldRouteGauge] = boldYieldVault, boldYieldAsset
	c := boldDiagnosticTestClient(f.headerTime)
	c.stakeDAORPC = f
	s.dial = func(context.Context, string) (stakeDAORPC, error) { return c, nil }
	r, err := s.PrepareCalculation(context.Background(), "ethereum", CalculationOptions{Gauges: []common.Address{boldRouteGauge}})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.calls) != 0 {
		t.Fatal("preparation read price-clock diagnostics")
	}
	e, _ := s.calculations.get("ethereum", r.CalculationID)
	e.prices.contracts = prices.NewTokenPriceService(stakeDAOEngineQuotes{e.prices}, boldClockRejectSource{})
	return s, e, c, r.CalculationID
}

func TestCalculationBOLDPriceDiagnosticIsCachedAndNeverAdmitsRejectedQuote(t *testing.T) {
	s, e, c, id := prepareBOLDPriceDiagnosticFixture(t)
	r, err := s.CalculatePreparedPools(context.Background(), "ethereum", id, 8)
	if err != nil {
		t.Fatal(err)
	}
	p := r.Pools[0]
	d := p.Diagnostics.BOLDPrice
	if p.TVL != nil || p.APR != nil || d == nil || d.Status != "complete" || d.Reason != "observation_too_old" || d.ReadAttempt != 1 || d.CacheHit || len(c.calls) != 3 {
		t.Fatalf("diagnostic changed price decision or is absent: %+v", r)
	}
	if _, err := e.prices.GetTokenQuote(context.Background(), boldYieldAsset, 1); !errors.Is(err, prices.ErrPriceUnavailable) {
		t.Fatal("diagnostic inserted a quote")
	}
	readAt := d.ReadAt
	// Public JSON data must not mutate evidence cached in the calculation.
	d.Reads[0].Reason = "caller mutation"
	r, err = s.CalculatePreparedPools(context.Background(), "ethereum", id, 8)
	if err != nil {
		t.Fatal(err)
	}
	d = r.Pools[0].Diagnostics.BOLDPrice
	if !d.CacheHit || len(c.calls) != 3 || d.Reads[0].Reason == "caller mutation" || !d.ReadAt.Equal(readAt) || d.ReadAttempt != 1 {
		t.Fatalf("cached evidence was reread/mutated: %+v", d)
	}
}

func TestCalculationBOLDPriceDiagnosticPartialRetryHasLimit(t *testing.T) {
	s, _, c, id := prepareBOLDPriceDiagnosticFixture(t)
	c.errors["ma_exp_time"] = rpc.HTTPError{StatusCode: 503, Body: []byte("SECRET")}
	for i := 1; i <= calculationMaxAttempts; i++ {
		r, err := s.CalculatePreparedPools(context.Background(), "ethereum", id, 8)
		if err != nil {
			t.Fatal(err)
		}
		d := r.Pools[0].Diagnostics.BOLDPrice
		if d.Status != "partial" || d.ReadAttempt != i || d.CacheHit {
			t.Fatalf("incorrect partial read retry: %+v", d)
		}
	}
	r, err := s.CalculatePreparedPools(context.Background(), "ethereum", id, 8)
	if err != nil || !r.Pools[0].Diagnostics.BOLDPrice.CacheHit || len(c.calls) != 3*calculationMaxAttempts {
		t.Fatal("unbounded diagnostic retry", err)
	}
}

func TestCalculationBOLDPriceEvidenceNotCommittedOnReorg(t *testing.T) {
	s, e, c, id := prepareBOLDPriceDiagnosticFixture(t)
	f := c.stakeDAORPC.(*fixtureRPC)
	c.onRead = func(method string) {
		if method == "price_oracle" {
			f.reorg = true
		}
	}
	r, err := s.CalculatePreparedPools(context.Background(), "ethereum", id, 8)
	if r != nil || !errors.Is(err, ErrCalculationSnapshot) || len(c.calls) != 3 || e.boldPrice != nil || e.boldPriceAttempts != 0 {
		t.Fatal("orphaned clock evidence committed or returned", err)
	}
	if _, err := s.calculations.get("ethereum", id); !errors.Is(err, ErrCalculationMissing) {
		t.Fatal("orphaned diagnostic can be reused")
	}
}

func TestBOLDPriceDiagnosticSkipsUnrelatedAndPendingRoutes(t *testing.T) {
	pool := dto.StakeDAOPool{GaugeAddress: boldRouteGauge, AssetAddress: boldYieldAsset, ProtocolID: "0xc715e373"}
	task := dto.StakeDAOCalculationTask{Resolution: prices.Resolution{Token: boldYieldAsset, Contract: boldYieldAsset, Method: "ma_last_time", Reason: boldClockRouteRejection}}
	if !needsBOLDPriceDiagnostic([]dto.StakeDAOPool{pool}, []dto.StakeDAOCalculationTask{task}) {
		t.Fatal("clock rejection not selected")
	}
	if needsBOLDPriceDiagnostic(nil, []dto.StakeDAOCalculationTask{task}) {
		t.Fatal("unselected pool triggered extra RPC")
	}
	task.Reason = "budget_exceeded_before_start"
	if needsBOLDPriceDiagnostic([]dto.StakeDAOPool{pool}, []dto.StakeDAOCalculationTask{task}) {
		t.Fatal("unstarted price triggered diagnostics")
	}
}
