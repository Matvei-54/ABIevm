BEGIN;
CREATE TABLE stakedao_fee_estimates (
 chain_id BIGINT NOT NULL CHECK(chain_id=1),
 pool_address BYTEA NOT NULL CHECK(octet_length(pool_address)=20),
 gauge_address BYTEA NOT NULL CHECK(octet_length(gauge_address)=20),
 model_version INTEGER NOT NULL CHECK(model_version=1),
 window_days INTEGER NOT NULL CHECK(window_days IN (1,7,30)),
 end_block BIGINT NOT NULL CHECK(end_block>0),
 end_hash BYTEA NOT NULL CHECK(octet_length(end_hash)=32),
 end_timestamp BIGINT NOT NULL CHECK(end_timestamp>0),
 payload JSONB NOT NULL CHECK(octet_length(payload::text)<=524288),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 PRIMARY KEY(chain_id,pool_address,gauge_address,model_version,window_days,end_hash)
);
CREATE INDEX stakedao_fee_estimates_latest ON stakedao_fee_estimates
(chain_id,pool_address,gauge_address,model_version,end_block DESC,window_days DESC);
COMMIT;
