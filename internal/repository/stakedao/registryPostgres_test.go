package stakedao

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math/big"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	service "ABIevm/internal/service/stakedao"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Integration tests opt in to a dedicated DB, and isolate all DDL in a fresh
// schema. DATABASE_URL is deliberately never used by tests.
func postgresFixture(t *testing.T) (*RegistryPostgres, string) {
	t.Helper()
	dsn := os.Getenv("STAKEDAO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set STAKEDAO_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("test Postgres config unavailable")
	}
	var random [8]byte
	if _, err = rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	schema := "registry_test_" + hex.EncodeToString(random[:])
	identifier := pgx.Identifier{schema}.Sanitize()
	if _, err = admin.Exec(ctx, `CREATE SCHEMA `+identifier); err != nil {
		admin.Close()
		t.Fatal("cannot create isolated test schema")
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	params := parsed.Query()
	params.Set("search_path", schema)
	parsed.RawQuery = params.Encode()
	schemaURL := parsed.String()
	config, err := pgxpool.ParseConfig(schemaURL)
	if err != nil {
		t.Fatal("test schema config unavailable")
	}
	config.MaxConns = 5
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	r := &RegistryPostgres{pool: pool}
	t.Cleanup(func() {
		r.Close()
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := admin.Exec(cleanup, `DROP SCHEMA `+identifier+` CASCADE`)
		admin.Close()
		if err != nil {
			t.Error("test schema cleanup failed")
		}
	})
	for _, name := range []string{"000001_registry.up.sql", "000002_swap_history.up.sql", "000003_bold_automation.up.sql"} {
		migration, e := os.ReadFile("../../../migrations/" + name)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = pool.Exec(ctx, string(migration)); e != nil {
			t.Fatalf("migration %s failed: %v", name, e)
		}
	}
	return r, schemaURL
}
func testKey() service.RegistryKey {
	return service.RegistryKey{ChainID: 1, Platform: "stakedao", Controller: common.HexToAddress("0x1234")}
}
func testEvent(block uint64, vault string) service.RegistryEvent {
	return service.RegistryEvent{Kind: service.RegistryVaultRegistered, Info: service.StakeDAOVaultInfo{Gauge: common.HexToAddress("0xaa"), Vault: common.HexToAddress(vault), Asset: common.HexToAddress("0xbb"), RewardReceiver: common.HexToAddress("0xcc"), ProtocolID: [4]byte{0xc7, 0x15, 0xe3, 0x73}}, Block: block, BlockHash: common.HexToHash("0x01"), TxHash: common.HexToHash("0x02")}
}
func acquire(t *testing.T, r *RegistryPostgres, key service.RegistryKey) service.RegistrySession {
	t.Helper()
	s, err := r.Acquire(context.Background(), key, 1)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPostgresEventsCursorAndRewind(t *testing.T) {
	r, _ := postgresFixture(t)
	s := acquire(t, r, testKey())
	defer s.Close()
	ctx := context.Background()
	cursor, err := s.Cursor(ctx)
	if err != nil || cursor.Last != nil {
		t.Fatal("new registry already has a cursor")
	}
	first := service.RegistryCheckpoint{Block: 1500, Hash: common.HexToHash("0x10")}
	if err = s.SaveRange(ctx, 1, first, []service.RegistryEvent{testEvent(100, "0x11")}); err != nil {
		t.Fatal(err)
	}
	next := service.RegistryCheckpoint{Block: 3000, Hash: common.HexToHash("0x20")}
	if err = s.SaveRange(ctx, 1501, next, []service.RegistryEvent{testEvent(2000, "0x22")}); err != nil {
		t.Fatal(err)
	}
	all, err := s.Registrations(ctx, 3000)
	if err != nil || len(all) != 1 || all[0].Vault != common.HexToAddress("0x22") {
		t.Fatalf("latest version: %+v %v", all, err)
	}
	old, err := s.Registrations(ctx, 1500)
	if err != nil || old[0].Vault != common.HexToAddress("0x11") {
		t.Fatal("historical version lost")
	}
	prev, err := s.PreviousCheckpoint(ctx, 3000)
	if err != nil || prev.Block != 1500 || prev.Hash != first.Hash {
		t.Fatal("checkpoint history lost")
	}
	if err = s.Rewind(ctx, first); err != nil {
		t.Fatal(err)
	}
	all, err = s.Registrations(ctx, 3000)
	if err != nil || len(all) != 1 || all[0].Vault != common.HexToAddress("0x11") {
		t.Fatal("orphaned registration survived rewind")
	}
	cursor, err = s.Cursor(ctx)
	if err != nil || cursor.Last.Block != 1500 || cursor.Last.Hash != first.Hash {
		t.Fatal("cursor did not rewind with events")
	}
	if err = s.SaveRange(ctx, 1501, next, nil); err != nil {
		t.Fatal(err)
	} // empty ranges are durable too
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	again := acquire(t, r, testKey())
	defer again.Close()
	cursor, err = again.Cursor(ctx)
	if err != nil || cursor.Last.Block != 3000 {
		t.Fatal("cursor did not survive a new DB session")
	}
}

func TestPostgresRollsBackEventsWhenCheckpointWriteFails(t *testing.T) {
	r, _ := postgresFixture(t)
	s := acquire(t, r, testKey())
	defer s.Close()
	ctx := context.Background()
	_, err := r.pool.Exec(ctx, `CREATE FUNCTION fail_checkpoint() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'simulated checkpoint failure'; END $$;
 CREATE TRIGGER fail_checkpoint BEFORE INSERT ON registry_checkpoints FOR EACH ROW EXECUTE FUNCTION fail_checkpoint();`)
	if err != nil {
		t.Fatal(err)
	}
	err = s.SaveRange(ctx, 1, service.RegistryCheckpoint{Block: 1500, Hash: common.HexToHash("0x10")}, []service.RegistryEvent{testEvent(100, "0x11")})
	if !errors.Is(err, service.ErrRegistryUnavailable) {
		t.Fatalf("checkpoint error not surfaced safely: %v", err)
	}
	cursor, err := s.Cursor(ctx)
	if err != nil || cursor.Last != nil {
		t.Fatal("failed transaction advanced cursor")
	}
	var count int
	if err = r.pool.QueryRow(ctx, `SELECT count(*) FROM registry_events`).Scan(&count); err != nil || count != 0 {
		t.Fatal("failed transaction left partial history")
	}
}

func TestPostgresLocksCancelAndDoNotLeakIntoPool(t *testing.T) {
	r, _ := postgresFixture(t)
	first := acquire(t, r, testKey())
	defer first.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if second, err := r.Acquire(ctx, testKey(), 1); err == nil {
		second.Close()
		t.Fatal("two writers acquired the same stream")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	retry, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	third, err := r.Acquire(retry, testKey(), 1)
	if err != nil {
		t.Fatalf("canceled session leaked an advisory lock: %v", err)
	}
	third.Close()
}

func TestPostgresSeparatesNetworksAndRejectsChangedStart(t *testing.T) {
	r, _ := postgresFixture(t)
	a := acquire(t, r, testKey())
	defer a.Close()
	ctx := context.Background()
	if err := a.SaveRange(ctx, 1, service.RegistryCheckpoint{Block: 1500, Hash: common.HexToHash("0x10")}, []service.RegistryEvent{testEvent(100, "0x11")}); err != nil {
		t.Fatal(err)
	}
	key := testKey()
	key.ChainID = 10
	b := acquire(t, r, key)
	defer b.Close()
	if all, err := b.Registrations(ctx, 1500); err != nil || len(all) != 0 {
		t.Fatal("registrations leaked between chain IDs")
	}
	a.Close()
	if other, err := r.Acquire(ctx, testKey(), 2); err == nil {
		other.Close()
		t.Fatal("changed deployment block silently reused old registry")
	}
}

func TestPostgresUpDownAndStartupValidation(t *testing.T) {
	r, dsn := postgresFixture(t)
	ctx := context.Background()
	ready, err := OpenRegistryPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	ready.Close()
	down, err := os.ReadFile("../../../migrations/000001_registry.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down migration failed: %v", err)
	}
	if opened, err := OpenRegistryPostgres(ctx, dsn); err == nil {
		opened.Close()
		t.Fatal("missing schema accepted at startup")
	}
	up, err := os.ReadFile("../../../migrations/000001_registry.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.pool.Exec(ctx, string(up)); err != nil {
		t.Fatal("up after down failed")
	}
}

func TestPostgresConnectionErrorsDoNotExposeCredentials(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := OpenRegistryPostgres(ctx, "postgres://user:private-key@127.0.0.1:1/db?sslmode=disable")
	if err == nil || strings.Contains(err.Error(), "private-key") || strings.Contains(err.Error(), "postgres://") {
		t.Fatal("unsafe connection error")
	}
}

func TestPostgresBoundsCheckpointsWithoutDroppingRegistrationHistory(t *testing.T) {
	r, _ := postgresFixture(t)
	s := acquire(t, r, testKey())
	defer s.Close()
	ctx := context.Background()
	for i := uint64(0); i < 24; i++ {
		var events []service.RegistryEvent
		if i == 0 {
			events = []service.RegistryEvent{testEvent(100, "0x11")}
		}
		if err := s.SaveRange(ctx, i*1500+1, service.RegistryCheckpoint{Block: (i + 1) * 1500, Hash: common.HexToHash("0x10")}, events); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM registry_checkpoints`).Scan(&count); err != nil || count != service.RegistryCheckpointWindow {
		t.Fatalf("checkpoint retention failed: %d %v", count, err)
	}
	all, err := s.Registrations(ctx, 36000)
	if err != nil || len(all) != 1 || all[0].Vault != common.HexToAddress("0x11") {
		t.Fatal("checkpoint pruning removed registrations")
	}
}

func testSwapKey() service.SwapKey {
	return service.SwapKey{ChainID: 1, Platform: "stakedao", Pool: common.HexToAddress("0xaa"), Event: crypto.Keccak256Hash([]byte("TokenExchange(address,int128,uint256,int128,uint256)"))}
}
func testSwap(block uint64) types.Log {
	data := make([]byte, 128)
	data[63] = 10
	data[95] = 1
	data[127] = 9
	return types.Log{Address: testSwapKey().Pool, BlockNumber: block, BlockHash: (&types.Header{Number: new(big.Int).SetUint64(block), Time: block + 1}).Hash(), TxHash: common.BigToHash(new(big.Int).SetUint64(block + 123)), Topics: []common.Hash{testSwapKey().Event, common.HexToHash("0x12")}, Data: data}
}
func testSwapPoint(block uint64) service.RegistryCheckpoint {
	return service.RegistryCheckpoint{Block: block, Hash: (&types.Header{Number: new(big.Int).SetUint64(block), Time: block + 1}).Hash()}
}
func TestPostgresSwapHistoryCoverageIdempotencyAndIsolation(t *testing.T) {
	db, _ := postgresFixture(t)
	ctx := context.Background()
	key := testSwapKey()
	session, e := db.AcquireSwaps(ctx, key)
	if e != nil {
		t.Fatal(e)
	}
	defer session.Close()
	if e = session.SaveSwapRange(ctx, 100, testSwapPoint(109), []types.Log{testSwap(105)}); e != nil {
		t.Fatal(e)
	}
	if e = session.SaveSwapRange(ctx, 105, testSwapPoint(120), []types.Log{testSwap(105), testSwap(118)}); e != nil {
		t.Fatal(e)
	}
	if e = session.SaveSwapRange(ctx, 90, testSwapPoint(99), nil); e != nil {
		t.Fatal(e)
	}
	coverage, e := session.Coverage(ctx, 1, 200)
	if e != nil || len(coverage) != 1 || coverage[0].From != 90 || coverage[0].Through.Block != 120 {
		t.Fatalf("overlap/backfill failed: %+v %v", coverage, e)
	}
	logs, e := session.Swaps(ctx, 100, 110)
	if e != nil || len(logs) != 1 || !bytes.Equal(logs[0].Data, testSwap(105).Data) || len(logs[0].Topics) != 2 || logs[0].Topics[1] != testSwap(105).Topics[1] {
		t.Fatalf("round-trip or historic slice failed: %+v %v", logs, e)
	}
	bad := testSwap(105)
	bad.Data = append([]byte(nil), bad.Data...)
	bad.Data[127] = 8
	if e = session.SaveSwapRange(ctx, 100, testSwapPoint(120), []types.Log{bad}); e == nil {
		t.Fatal("conflicting cached event accepted")
	}
	logs, e = session.Swaps(ctx, 1, 200)
	if e != nil || len(logs) != 2 || logs[0].Data[127] != 9 {
		t.Fatal("failed range changed durable data")
	}
	if e = session.SaveSwapRange(ctx, 200, testSwapPoint(209), nil); e != nil {
		t.Fatal(e)
	}
	point, e := session.Cursor(ctx)
	if e != nil || point == nil || point.Block != 209 {
		t.Fatal("empty-range cursor not saved")
	}
	other := key
	other.ChainID = 137
	second, e := db.AcquireSwaps(ctx, other)
	if e != nil {
		t.Fatal(e)
	}
	got, e := second.Swaps(ctx, 1, 300)
	_ = second.Close()
	if e != nil || len(got) != 0 {
		t.Fatal("cross-chain cache collision")
	}
	if e = session.DropSwapRange(ctx, coverage[0]); e != nil {
		t.Fatal(e)
	}
	logs, e = session.Swaps(ctx, 1, 300)
	if e != nil || len(logs) != 0 {
		t.Fatal("orphaned events retained")
	}
	point, e = session.Cursor(ctx)
	if e != nil || point.Block != 209 {
		t.Fatal("unrelated coverage lost")
	}
	rest, e := session.Coverage(ctx, 1, 300)
	if e != nil || len(rest) != 1 {
		t.Fatal(e)
	}
	if e = session.DropSwapRange(ctx, rest[0]); e != nil {
		t.Fatal(e)
	}
	point, e = session.Cursor(ctx)
	if e != nil || point != nil {
		t.Fatal("invalidated cursor not reset")
	}
}
func TestPostgresSwapLocksAndReopen(t *testing.T) {
	db, dsn := postgresFixture(t)
	ctx := context.Background()
	key := testSwapKey()
	first, e := db.AcquireSwaps(ctx, key)
	if e != nil {
		t.Fatal(e)
	}
	if e = first.SaveSwapRange(ctx, 10, testSwapPoint(20), []types.Log{testSwap(15)}); e != nil {
		t.Fatal(e)
	}
	reopened, e := OpenRegistryPostgres(ctx, dsn)
	if e != nil {
		t.Fatal(e)
	}
	defer reopened.Close()
	blocked, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if session, e := reopened.AcquireSwaps(blocked, key); e == nil {
		session.Close()
		t.Fatal("stream lock not exclusive across pools")
	}
	_ = first.Close()
	second, e := reopened.AcquireSwaps(ctx, key)
	if e != nil {
		t.Fatal(e)
	}
	defer second.Close()
	point, e := second.Cursor(ctx)
	if e != nil || point == nil || point.Block != 20 {
		t.Fatal("new pool lost cursor")
	}
	logs, e := second.Swaps(ctx, 10, 20)
	if e != nil || len(logs) != 1 {
		t.Fatal("new pool lost logs")
	}
}

func TestSwapMigrationRequiredWithoutResettingRegistry(t *testing.T) {
	db, dsn := postgresFixture(t)
	ctx := context.Background()
	session, e := db.Acquire(ctx, testKey(), 1)
	if e != nil {
		t.Fatal(e)
	}
	_ = session.Close()
	down, e := os.ReadFile("../../../migrations/000002_swap_history.down.sql")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.pool.Exec(ctx, string(down)); e != nil {
		t.Fatal(e)
	}
	if opened, e := OpenRegistryPostgres(ctx, dsn); e == nil {
		opened.Close()
		t.Fatal("missing swap schema accepted")
	} else if !strings.Contains(e.Error(), "000002_swap_history.up.sql") || strings.Contains(e.Error(), "000001") {
		t.Fatalf("existing DB received ambiguous migration instruction: %v", e)
	}
	// Existing Controller history remains available after rolling back only swaps.
	session, e = db.Acquire(ctx, testKey(), 1)
	if e != nil {
		t.Fatal("registry affected by swap migration")
	}
	_ = session.Close()
	up, e := os.ReadFile("../../../migrations/000002_swap_history.up.sql")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.pool.Exec(ctx, string(up)); e != nil {
		t.Fatal(e)
	}
	ready, e := OpenRegistryPostgres(ctx, dsn)
	if e != nil {
		t.Fatal(e)
	}
	ready.Close()
}

func TestBOLDPostgresQueueAndVerifiedCacheSurviveRestart(t *testing.T) {
	db, dsn := postgresFixture(t)
	ctx := context.Background()
	session, err := db.AcquireBOLD(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state, err := session.Load(ctx)
	if err != nil || state != nil {
		t.Fatal("unexpected initial state", err)
	}
	state = &service.BOLDAutoReport{DiscoveryStartBlock: 100, Status: "checking", Results: []service.BOLDAutoResult{}}
	if err := session.Save(ctx, state); err != nil {
		t.Fatal(err)
	}
	checkpoint := service.RegistryCheckpoint{Block: 110, Hash: common.HexToHash("0x110")}
	first := service.BOLDCampaignRecord{ID: 1, CreationBlock: 105, Start: 10, End: 20, FundingStatus: "verified_router_campaign_funding"}
	second := first
	second.ID = 2
	second.CreationBlock = 109
	if err := session.SaveDiscovery(ctx, 100, checkpoint, []service.BOLDCampaignRecord{first, second}); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenRegistryPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if lease, err := reopened.AcquireBOLD(ctx); !errors.Is(err, service.ErrBOLDAutoBusy) {
		if lease != nil {
			_ = lease.Close()
		}
		t.Fatal("second worker acquired active BOLD lease")
	}
	if err := session.SaveDiscovery(ctx, 112, checkpoint, nil); err == nil {
		t.Fatal("non-contiguous progress accepted")
	}
	publication := []byte(`{"version":1,"root":"verified-fixture"}`)
	if err := session.SavePublication(ctx, 1, publication); err != nil {
		t.Fatal(err)
	}
	apr := "12.34"
	first.HistoricalAPR = &apr
	if err := session.SaveResult(ctx, service.BOLDAutoResult{Campaign: first, Root: common.HexToHash("0x99"), SnapshotBlock: 110, AttemptedAt: 123}); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	session, err = reopened.AcquireBOLD(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	state, err = session.Load(ctx)
	if err != nil || state.Cursor == nil || state.Cursor.Block != 110 {
		t.Fatal("durable cursor missing", err)
	}
	pending, err := session.Pending(ctx, 30, time.Now().Unix(), common.Hash{}, 2)
	if err != nil || len(pending) != 1 || pending[0].Campaign.ID != 2 {
		t.Fatal("completed campaign re-queued", err)
	}
	results, err := session.Results(ctx, 20)
	if err != nil || len(results) != 2 || results[1].Campaign.HistoricalAPR == nil {
		t.Fatal("historical result lost", err)
	}
	raw, err := session.Publication(ctx, 1)
	if err != nil || !bytes.Equal(raw, publication) {
		t.Fatal("verified allocation cache missing", err)
	}
	// A failed range must not write any campaigns or advance its checkpoint.
	third := first
	third.ID = 3
	third.CreationBlock = 999
	if err := session.SaveDiscovery(ctx, 111, service.RegistryCheckpoint{Block: 120, Hash: common.HexToHash("0x120")}, []service.BOLDCampaignRecord{third}); err == nil {
		t.Fatal("invalid range committed")
	}
	state, _ = session.Load(ctx)
	if state.Cursor.Block != 110 {
		t.Fatal("failed range advanced cursor")
	}
	_, err = reopened.pool.Exec(ctx, `UPDATE stakedao_bold_publications SET sha256=$1`, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Publication(ctx, 1); !errors.Is(err, service.ErrBOLDAutoStorage) {
		t.Fatal("corrupt publication cache accepted")
	}
	if err := session.ResetDiscovery(ctx); err != nil {
		t.Fatal(err)
	}
	results, err = session.Results(ctx, 20)
	if err != nil || len(results) != 0 {
		t.Fatal("orphaned discovery results retained")
	}
}

func TestMissingBOLDSchemaDoesNotDisableRegistry(t *testing.T) {
	db, dsn := postgresFixture(t)
	ctx := context.Background()
	down, err := os.ReadFile("../../../migrations/000003_bold_automation.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(ctx, string(down)); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenRegistryPostgres(ctx, dsn)
	if err != nil {
		t.Fatal("optional BOLD migration disabled existing app", err)
	}
	defer reopened.Close()
	if _, err := reopened.AcquireBOLD(ctx); !errors.Is(err, service.ErrBOLDAutoSchema) {
		t.Fatal("missing migration was not reported clearly", err)
	}
}

func TestBOLDHistoricalReadIsIndependentOfWorkerLeaseAndAsOfBlock(t *testing.T) {
	db, dsn := postgresFixture(t)
	ctx := context.Background()
	session, err := db.AcquireBOLD(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if err := session.Save(ctx, &service.BOLDAutoReport{DiscoveryStartBlock: 1}); err != nil {
		t.Fatal(err)
	}
	records := []service.BOLDCampaignRecord{}
	for id := uint64(1); id <= 5; id++ {
		records = append(records, service.BOLDCampaignRecord{ID: id, CreationBlock: id, Start: 1, End: id * 100, FundingStatus: "verified_router_campaign_funding"})
	}
	if err := session.SaveDiscovery(ctx, 1, service.RegistryCheckpoint{Block: 10, Hash: common.HexToHash("0x10")}, records); err != nil {
		t.Fatal(err)
	}
	for i, c := range records {
		block := []uint64{20, 40, 50, 60, 80}[i]
		if c.ID == 4 {
			c.End = 50
		}
		if c.ID == 5 {
			c.End = 200
		}
		value := "18.9967839408320912"
		c.HistoricalAPR = &value
		c.AllocationStatus = "historical_estimate_available"
		if c.ID == 3 {
			c.HistoricalAPR = nil
		}
		hash, root := common.BigToHash(new(big.Int).SetUint64(block)), common.HexToHash("0x123")
		c.Allocation = &service.BOLDAllocationEvidence{CampaignID: c.ID, Vault: boldDBVault, Start: c.Start, End: c.End, SnapshotHash: hash, Publication: &service.BOLDPublicationEvidence{Root: root}, Valuation: &service.BOLDHistoricalValuation{Status: "estimate_available", AssetHistory: &service.BOLDAssetHistory{Status: "reconciled"}}}
		if err := session.SaveResult(ctx, service.BOLDAutoResult{Campaign: c, SnapshotBlock: block, SnapshotHash: hash, Root: root}); err != nil {
			t.Fatal(err)
		}
		// Discovery's end_timestamp is immutable for a real campaign. Adjust it here
		// solely to exercise a later-confirmed observation of an older period.
		if _, err := db.pool.Exec(ctx, `UPDATE stakedao_bold_campaigns SET end_timestamp=$1 WHERE campaign_id=$2`, int64(c.End), int64(c.ID)); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := OpenRegistryPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	worker := service.NewBOLDAutomation(reopened) // no scheduler/RPC startup
	for _, tc := range []struct{ block, id uint64 }{{19, 0}, {20, 1}, {39, 1}, {40, 2}, {70, 2}, {80, 5}, {100, 5}} {
		readCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		got, err := worker.GetHistoricalYield(readCtx, boldDBVault, tc.block)
		cancel()
		if err != nil {
			t.Fatal("yield read blocked on worker lease", err)
		}
		if tc.id == 0 {
			if got.APR != nil {
				t.Fatal("future confirmation returned")
			}
			continue
		}
		if got.APR == nil || *got.APR != "18.9967839408320912" || got.CampaignID == nil || *got.CampaignID != tc.id || *got.SnapshotBlock > tc.block {
			t.Fatalf("wrong durable as-of selection %+v", got)
		}
	}
}

func TestPostgresRejectsEscapedURIWithoutChangingPasswords(t *testing.T) {
	for _, text := range []string{`postgres\://user:private-key@127.0.0.1:5432/db?sslmode\\\\=disable`, `postgresql\://user:private-key@localhost/db`, `postgres://user:private-key@localhost/db?sslmode\=disable`, `postgres://user:private-key@localhost/db?sslmode%5c=disable`, `DATABASE_URL=postgres://user:private-key@localhost/db?sslmode=disable`, ``} {
		_, err := parseRegistryPostgresConfig(text)
		if err == nil || strings.Contains(err.Error(), "private-key") || strings.Contains(err.Error(), "user:") {
			t.Fatalf("escaped URI accepted or credentials exposed: %v", err)
		}
	}
	for _, tc := range []struct{ text, password string }{
		{`postgres://user:private-key@127.0.0.1:5432/abievm?sslmode=disable`, "private-key"},
		{`postgresql://user:private%5Ckey@127.0.0.1:5432/abievm?sslmode=disable`, "private\\key"},
		{`host=127.0.0.1 port=5432 dbname=abievm user=user password='private\\key' sslmode=disable`, "private\\key"},
	} {
		config, err := parseRegistryPostgresConfig(tc.text)
		if err != nil {
			t.Fatal("valid configuration rejected", err)
		}
		if config.ConnConfig.Host != "127.0.0.1" || config.ConnConfig.Database != "abievm" || config.ConnConfig.Port != 5432 || config.ConnConfig.Password != tc.password || config.ConnConfig.TLSConfig != nil {
			t.Fatal("valid connection target or password changed")
		}
	}
}

func TestPostgresLPLiquidityRoundTripUsesExistingSwapSchema(t *testing.T) {
	r, _ := postgresFixture(t)
	ctx := context.Background()
	key := service.SwapKey{ChainID: 1, Platform: "stakedao", Pool: common.HexToAddress("0xdb74dfdd3bb46be8ce6c33dc9d82777bcfc3ded5"), Event: crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))}
	session, err := r.AcquireSwaps(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	l := types.Log{Address: key.Pool, BlockNumber: 90, BlockHash: common.HexToHash("0xa1"), TxHash: common.HexToHash("0xb1"), TxIndex: 2, Index: 3, Topics: []common.Hash{key.Event, common.HexToHash("0x123"), {}}, Data: new(big.Int).Mul(big.NewInt(10), big.NewInt(1000000000000000000)).FillBytes(make([]byte, 32))}
	if err := session.SaveSwapRange(ctx, 1, service.RegistryCheckpoint{Block: 100, Hash: common.HexToHash("0xc1")}, []types.Log{l}); err != nil {
		t.Fatal("LP stream could not use existing 000002 schema", err)
	}
	rows, err := session.Swaps(ctx, 1, 100)
	if err != nil || len(rows) != 1 || rows[0].Topics[2] != l.Topics[2] || rows[0].Topics[1] != l.Topics[1] || rows[0].TxHash != l.TxHash || rows[0].Index != l.Index || new(big.Int).SetBytes(rows[0].Data).Cmp(new(big.Int).SetBytes(l.Data)) != 0 {
		t.Fatal("LP event changed in PostgreSQL round trip", err)
	}
	var size int
	if err := r.pool.QueryRow(ctx, `SELECT octet_length(event_data) FROM swap_events WHERE event_topic=$1`, key.Event.Bytes()).Scan(&size); err != nil || size != 128 {
		t.Fatal("LP payload violates unchanged column constraint", err)
	}
}

func TestPostgresStartupDiagnosticsIdentifyStageWithoutSecrets(t *testing.T) {
	for _, tc := range []struct {
		stage             string
		err               error
		reason, migration string
	}{
		{"connect", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, "connection_refused", ""},
		{"connect", context.DeadlineExceeded, "connection_timeout", ""},
		{"connect", &net.DNSError{Err: "private-key"}, "dns_lookup_failed", ""},
		{"connect", &pgconn.PgError{Code: "28P01", Message: "private-key", Detail: "private-key"}, "authentication_failed", ""},
		{"connect", &pgconn.PgError{Code: "3D000", Message: "private-key"}, "database_not_found", ""},
		{"connect", &pgconn.PgError{Code: "42704", Message: "private-key"}, "connection_parameter_rejected", ""},
		{"registry_schema", &pgconn.PgError{Code: "42P01", Message: "private-key"}, "schema_missing", "000001_registry.up.sql"},
		{"swap_schema", &pgconn.PgError{Code: "42703", Message: "private-key"}, "schema_missing", "000002_swap_history.up.sql"},
		{"registry_schema", &pgconn.PgError{Code: "42501", Message: "private-key"}, "permission_denied", ""},
		{"connect", &pgconn.PgError{Code: "private-key", Message: "private-key"}, "connection_failed", ""},
	} {
		err := registryStartupFailure(tc.stage, tc.err)
		var detail *postgresStartupError
		if !errors.As(err, &detail) || detail.stage != tc.stage || detail.reason != tc.reason || strings.Contains(err.Error(), "private-key") {
			t.Fatal("incorrect or unsafe startup diagnostic", err)
		}
		if tc.migration != "" {
			if !strings.Contains(err.Error(), tc.migration) {
				t.Fatal("missing precise migration hint", err)
			}
		} else if strings.Contains(err.Error(), "migrations/") {
			t.Fatal("connection/permission failure incorrectly attributed to migrations", err)
		}
	}
}

func TestPostgresStartupSeparatesWrongTargetFromMissingSchema(t *testing.T) {
	_, dsn := postgresFixture(t)
	ctx := context.Background()
	base, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, stage, reason string
		change              func(*url.URL)
	}{
		{"database", "connect", "database_not_found", func(u *url.URL) { u.Path = "/missing_" + u.Query().Get("search_path") }},
		{"role", "connect", "authentication_failed", func(u *url.URL) { u.User = url.UserPassword("missing_"+u.Query().Get("search_path"), "private-key") }},
		{"parameter", "connect", "connection_parameter_rejected", func(u *url.URL) {
			q := u.Query()
			q.Set("nonexistent_startup_parameter", "private-key")
			u.RawQuery = q.Encode()
		}},
		{"search_path", "registry_schema", "schema_missing", func(u *url.URL) {
			q := u.Query()
			q.Set("search_path", "missing_"+q.Get("search_path"))
			u.RawQuery = q.Encode()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := *base
			tc.change(&target)
			opened, err := OpenRegistryPostgres(ctx, target.String())
			if opened != nil {
				opened.Close()
			}
			var detail *postgresStartupError
			if !errors.As(err, &detail) || detail.stage != tc.stage || detail.reason != tc.reason {
				t.Fatal("wrong startup diagnosis", err)
			}
			if strings.Contains(err.Error(), "private-key") {
				t.Fatal("credential leaked")
			}
			if tc.stage == "connect" && strings.Contains(err.Error(), "migrations/") {
				t.Fatal("connection problem reported as missing migration", err)
			}
		})
	}
}
