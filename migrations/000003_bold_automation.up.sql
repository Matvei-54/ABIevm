BEGIN;
-- The existing DATABASE_URL database and pool; no additional database/server.
CREATE TABLE stakedao_bold_state (
 chain_id BIGINT NOT NULL CHECK(chain_id=1),
 distributor BYTEA NOT NULL CHECK(octet_length(distributor)=20),
 vault BYTEA NOT NULL CHECK(octet_length(vault)=20),
 version INTEGER NOT NULL CHECK(version=1),
 start_block BIGINT NOT NULL CHECK(start_block>0),
 cursor_block BIGINT,
 cursor_hash BYTEA,
 report JSONB NOT NULL,
 updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 PRIMARY KEY(chain_id,distributor,vault),
 CHECK((cursor_block IS NULL AND cursor_hash IS NULL) OR
       (cursor_block IS NOT NULL AND cursor_hash IS NOT NULL AND cursor_block>=start_block AND octet_length(cursor_hash)=32))
);
CREATE TABLE stakedao_bold_campaigns (
 chain_id BIGINT NOT NULL,
 distributor BYTEA NOT NULL,
 vault BYTEA NOT NULL,
 campaign_id BIGINT NOT NULL CHECK(campaign_id>=0),
 creation_block BIGINT NOT NULL CHECK(creation_block>0),
 end_timestamp BIGINT NOT NULL CHECK(end_timestamp>0),
 attempted_at BIGINT NOT NULL DEFAULT 0 CHECK(attempted_at>=0),
 retry_after BIGINT NOT NULL DEFAULT 0 CHECK(retry_after>=0),
 attempt_root BYTEA CHECK(attempt_root IS NULL OR octet_length(attempt_root)=32),
 complete BOOLEAN NOT NULL DEFAULT false,
 result JSONB NOT NULL,
 PRIMARY KEY(chain_id,distributor,vault,campaign_id),
 FOREIGN KEY(chain_id,distributor,vault) REFERENCES stakedao_bold_state ON DELETE CASCADE
);
CREATE INDEX stakedao_bold_pending ON stakedao_bold_campaigns(chain_id,distributor,vault,complete,attempted_at,campaign_id);
CREATE TABLE stakedao_bold_publications (
 chain_id BIGINT NOT NULL,
 distributor BYTEA NOT NULL,
 vault BYTEA NOT NULL,
 campaign_id BIGINT NOT NULL,
 evidence BYTEA NOT NULL CHECK(octet_length(evidence)<=4194304),
 sha256 BYTEA NOT NULL CHECK(octet_length(sha256)=32),
 PRIMARY KEY(chain_id,distributor,vault,campaign_id),
 FOREIGN KEY(chain_id,distributor,vault,campaign_id) REFERENCES stakedao_bold_campaigns ON DELETE CASCADE
);
COMMIT;
