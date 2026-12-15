package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	service "ABIevm/internal/service/stakedao"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func feeEstimateError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && (pg.Code == "42P01" || pg.Code == "42703") {
		return service.ErrFeeEstimateSchema
	}
	return service.ErrFeeEstimateStorage
}
func (r *RegistryPostgres) SaveFeeEstimate(ctx context.Context, record service.FeeEstimateRecord) error {
	if err := record.Validate(); err != nil {
		return err
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return service.ErrFeeEstimateStorage
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return feeEstimateError(err)
	}
	defer func() {
		rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = tx.Rollback(rollback)
	}()
	args := []any{record.ChainID, record.Pool.Bytes(), record.Gauge.Bytes(), record.Version, record.Estimate.WindowDays}
	// Serialize save+prune for a pool/window across application processes.
	lock := "stakedao-fee-estimates:" + record.Pool.Hex() + ":" + record.Gauge.Hex()
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lock); err != nil {
		return feeEstimateError(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO stakedao_fee_estimates(chain_id,pool_address,gauge_address,model_version,window_days,end_block,end_hash,end_timestamp,payload)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT(chain_id,pool_address,gauge_address,model_version,window_days,end_hash)
 DO UPDATE SET end_block=EXCLUDED.end_block,end_timestamp=EXCLUDED.end_timestamp,payload=EXCLUDED.payload,updated_at=now()`, append(args, int64(record.Estimate.EndBlock), record.Estimate.EndBlockHash.Bytes(), int64(record.Estimate.EndTimestamp), payload)...)
	if err != nil {
		return feeEstimateError(err)
	}
	_, err = tx.Exec(ctx, `DELETE FROM stakedao_fee_estimates WHERE ctid IN
 (SELECT ctid FROM stakedao_fee_estimates WHERE chain_id=$1 AND pool_address=$2 AND gauge_address=$3 AND model_version=$4 AND window_days=$5 ORDER BY end_block DESC,end_hash DESC OFFSET $6)`, append(args, service.FeeEstimateKeepPerWindow)...)
	if err != nil {
		return feeEstimateError(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return feeEstimateError(err)
	}
	return nil
}
func (r *RegistryPostgres) LatestFeeEstimate(ctx context.Context, chainID int64, pool, gauge common.Address, asOfBlock, asOfTime uint64) (*service.FeeEstimateRecord, error) {
	if chainID != 1 || pool == (common.Address{}) || gauge == (common.Address{}) || asOfBlock == 0 || asOfBlock > math.MaxInt64 || asOfTime == 0 || asOfTime > math.MaxInt64 {
		return nil, errors.New("invalid fee estimate selection")
	}
	var raw []byte
	err := r.pool.QueryRow(ctx, `SELECT payload FROM stakedao_fee_estimates WHERE chain_id=$1 AND pool_address=$2 AND gauge_address=$3 AND model_version=$4 AND end_block<=$5 AND end_timestamp<=$6 ORDER BY end_block DESC,window_days DESC,end_hash DESC LIMIT 1`, chainID, pool.Bytes(), gauge.Bytes(), service.FeeEstimateVersion, int64(asOfBlock), int64(asOfTime)).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, feeEstimateError(err)
	}
	if len(raw) > service.FeeEstimateMaxBytes {
		return nil, service.ErrFeeEstimateStorage
	}
	var record service.FeeEstimateRecord
	if json.Unmarshal(raw, &record) != nil || record.Validate() != nil || record.ChainID != chainID || record.Pool != pool || record.Gauge != gauge || record.Estimate.EndBlock > asOfBlock || record.Estimate.EndTimestamp > asOfTime {
		return nil, service.ErrFeeEstimateStorage
	}
	return &record, nil
}
