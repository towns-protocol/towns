-- Schema for Postgres-backed River Registry RPC service (chainless replacement for River Chain 550)

CREATE TABLE IF NOT EXISTS chain_meta (
    id SMALLINT PRIMARY KEY CHECK (id = 1),
    chain_id BIGINT NOT NULL,
    registry_address BYTEA NOT NULL,
    owner_address BYTEA NOT NULL,
    last_node_index INTEGER NOT NULL DEFAULT 0,
    write_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    last_synced_block BIGINT NOT NULL DEFAULT 0
);

-- Existing databases must complete a fresh export before promotion.
ALTER TABLE chain_meta ADD COLUMN IF NOT EXISTS export_completed BOOLEAN NOT NULL DEFAULT FALSE;

-- Contains ONLY sealed blocks. Writes target the open block (MAX(block_num) + 1)
-- until the 2s block ticker seals it by inserting a row here.
CREATE TABLE IF NOT EXISTS blocks (
    block_num BIGINT PRIMARY KEY,
    block_hash BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS nodes (
    node_address BYTEA PRIMARY KEY,
    operator BYTEA NOT NULL,
    url TEXT NOT NULL,
    status SMALLINT NOT NULL,
    permanent_index INTEGER NOT NULL DEFAULT 0,
    comet_bft_pub_key BYTEA NOT NULL DEFAULT '\x0000000000000000000000000000000000000000000000000000000000000000'::bytea,
    seq BIGSERIAL NOT NULL
);

CREATE TABLE IF NOT EXISTS operators (
    operator_address BYTEA PRIMARY KEY,
    seq BIGSERIAL NOT NULL
);

CREATE TABLE IF NOT EXISTS config_managers (
    manager_address BYTEA PRIMARY KEY
);

CREATE TABLE IF NOT EXISTS config_settings (
    key BYTEA NOT NULL,
    block_number BIGINT NOT NULL,
    value BYTEA NOT NULL,
    PRIMARY KEY (key, block_number)
);

-- Dense 0-based idx guarantees O(log N) range scans for getPaginatedStreams(start, stop)
-- across millions of rows with zero OFFSET scans (streams are append-only).
CREATE TABLE IF NOT EXISTS streams (
    idx BIGINT NOT NULL UNIQUE,
    stream_id BYTEA PRIMARY KEY,
    last_miniblock_hash BYTEA NOT NULL,
    last_miniblock_num BIGINT NOT NULL,
    reserved0 BIGINT NOT NULL,
    flags BIGINT NOT NULL,
    nodes BYTEA[] NOT NULL,
    genesis_miniblock_hash BYTEA NOT NULL,
    genesis_miniblock BYTEA,
    created_block BIGINT NOT NULL,
    updated_block BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_streams_created_block ON streams (created_block);

-- Append-only per-node reverse index with removed_block tombstones so historical
-- blockNum snapshots remain immutable during multi-minute startup scans.
-- idx is dense 0..N-1 per node (rows are never deleted) and created_block never decreases with idx;
-- per-node paging and counts depend on both.
CREATE TABLE IF NOT EXISTS stream_nodes (
    node_address BYTEA NOT NULL,
    idx BIGINT NOT NULL,
    stream_id BYTEA NOT NULL,
    created_block BIGINT NOT NULL,
    removed_block BIGINT,
    PRIMARY KEY (node_address, idx)
);

-- Idempotent migration for DBs initialized before removed_block was added (R20).
ALTER TABLE stream_nodes ADD COLUMN IF NOT EXISTS removed_block BIGINT;
ALTER TABLE stream_nodes DROP CONSTRAINT IF EXISTS stream_nodes_node_address_stream_id_key;

CREATE UNIQUE INDEX IF NOT EXISTS idx_stream_nodes_active
    ON stream_nodes (node_address, stream_id)
    WHERE removed_block IS NULL;

-- Lets per-node paging and counts read only the tombstones. Changing it on a populated database scans the
-- whole table under this script's locks, even with no matching rows; build replacements CONCURRENTLY first.
CREATE INDEX IF NOT EXISTS idx_stream_nodes_removed
    ON stream_nodes (node_address)
    WHERE removed_block IS NOT NULL;

-- Covering index for per-node page range scans and block lookups.
CREATE INDEX IF NOT EXISTS idx_stream_nodes_covering
    ON stream_nodes (node_address, idx)
    INCLUDE (stream_id, created_block, removed_block);

-- One pre-image per changed stream and block, shared by replay and local writes.
-- Subsequent updates in the same open block must not overwrite that pre-image.
CREATE TABLE IF NOT EXISTS stream_history (
    stream_id BYTEA NOT NULL,
    block_num BIGINT NOT NULL,
    previous streams NOT NULL,
    PRIMARY KEY (stream_id, block_num)
);
CREATE INDEX IF NOT EXISTS idx_stream_history_block ON stream_history (block_num);

CREATE OR REPLACE FUNCTION save_stream_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO stream_history VALUES (OLD.stream_id, NEW.updated_block, OLD);
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER version_stream BEFORE UPDATE OF updated_block ON streams
    FOR EACH ROW WHEN (OLD.updated_block < NEW.updated_block)
    EXECUTE FUNCTION save_stream_version();

-- Called only on the uncommon path where the live row is newer than the read.
-- Fail closed if a reader outlives retention.
CREATE OR REPLACE FUNCTION prior_stream(sid BYTEA, at_block BIGINT) RETURNS streams
LANGUAGE plpgsql STABLE AS $$
DECLARE
    result streams;
BEGIN
    SELECT (previous).* INTO STRICT result FROM stream_history
    WHERE stream_id = sid AND block_num > at_block
    ORDER BY block_num LIMIT 1;
    IF result.updated_block > at_block THEN
        RAISE EXCEPTION 'stream history expired';
    END IF;
    RETURN result;
END;
$$;

CREATE TABLE IF NOT EXISTS event_logs (
    block_num BIGINT NOT NULL,
    tx_index INTEGER NOT NULL,
    log_index INTEGER NOT NULL,
    tx_hash BYTEA NOT NULL,
    address BYTEA NOT NULL,
    topic0 BYTEA NOT NULL,
    topic1 BYTEA,
    topic2 BYTEA,
    data BYTEA NOT NULL,
    PRIMARY KEY (block_num, log_index)
);

CREATE INDEX IF NOT EXISTS idx_event_logs_block_topic0 ON event_logs (block_num, topic0);

CREATE TABLE IF NOT EXISTS tx_receipts (
    tx_hash BYTEA PRIMARY KEY,
    block_num BIGINT NOT NULL,
    block_hash BYTEA NOT NULL,
    tx_index INTEGER NOT NULL,
    from_addr BYTEA NOT NULL,
    to_addr BYTEA NOT NULL,
    status SMALLINT NOT NULL,
    gas_used BIGINT NOT NULL,
    logs_json JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_tx_receipts_block_num ON tx_receipts (block_num);

CREATE TABLE IF NOT EXISTS nonces (
    address BYTEA PRIMARY KEY,
    nonce BIGINT NOT NULL
);
