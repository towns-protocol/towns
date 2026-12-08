package registry_rpc

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/towns-protocol/towns/core/contracts/river"
)

//go:embed schema.sql
var schemaSQL string

const (
	blockTickerAdvisoryLockID int64 = 0x52495645525F424C // "RIVER_BL"
	streamReplFactorMask            = uint64(0xFF)
)

type BlockInfo struct {
	Number    uint64
	Hash      common.Hash
	Timestamp uint64
}

type StoredLog struct {
	BlockNum uint64
	TxIndex  uint
	LogIndex uint
	TxHash   common.Hash
	Address  common.Address
	Topics   []common.Hash
	Data     []byte
}

type StoredReceipt struct {
	TxHash    common.Hash
	BlockNum  uint64
	BlockHash common.Hash
	TxIndex   uint
	From      common.Address
	To        common.Address
	Status    uint64
	GasUsed   uint64
	Logs      []StoredLog
}

type ChainMeta struct {
	ChainID         uint64
	RegistryAddress common.Address
	OwnerAddress    common.Address
	LastNodeIndex   uint32
	WriteEnabled    bool
	LastSyncedBlock uint64
}

type Store struct {
	pool *pgxpool.Pool
	abis *ContractABIs
}

func NewStore(pool *pgxpool.Pool, abis *ContractABIs) *Store {
	return &Store{pool: pool, abis: abis}
}

func (s *Store) Pool() *pgxpool.Pool { return s.pool }

func (s *Store) InitSchema(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, schemaSQL)
	return err
}

// EnsureMeta initializes chain_meta and a genesis block if not yet populated.
func (s *Store) EnsureMeta(
	ctx context.Context,
	chainID uint64,
	registryAddr common.Address,
	ownerAddr common.Address,
	initialBlock uint64,
	writeEnabled bool,
) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	_, err = tx.Exec(ctx, `
		INSERT INTO chain_meta (id, chain_id, registry_address, owner_address, last_node_index, write_enabled, last_synced_block)
		VALUES (1, $1, $2, $3, 0, $4, $5)
		ON CONFLICT (id) DO NOTHING
	`, int64(chainID), registryAddr.Bytes(), ownerAddr.Bytes(), writeEnabled, int64(initialBlock))
	if err != nil {
		return err
	}

	var blockCount int64
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM blocks`).Scan(&blockCount); err != nil {
		return err
	}
	if blockCount == 0 {
		h := ComputeSyntheticBlockHash(chainID, initialBlock)
		if _, err := tx.Exec(ctx, `
			INSERT INTO blocks (block_num, block_hash, created_at)
			VALUES ($1, $2, now())
			ON CONFLICT (block_num) DO NOTHING
		`, int64(initialBlock), h.Bytes()); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

func (s *Store) GetMeta(ctx context.Context) (*ChainMeta, error) {
	var (
		chainID         int64
		regBytes        []byte
		ownerBytes      []byte
		lastNodeIndex   int32
		writeEnabled    bool
		lastSyncedBlock int64
	)
	err := s.pool.QueryRow(ctx, `
		SELECT chain_id, registry_address, owner_address, last_node_index, write_enabled, last_synced_block
		FROM chain_meta WHERE id = 1
	`).Scan(&chainID, &regBytes, &ownerBytes, &lastNodeIndex, &writeEnabled, &lastSyncedBlock)
	if err != nil {
		return nil, err
	}
	return &ChainMeta{
		ChainID:         uint64(chainID),
		RegistryAddress: common.BytesToAddress(regBytes),
		OwnerAddress:    common.BytesToAddress(ownerBytes),
		LastNodeIndex:   uint32(lastNodeIndex),
		WriteEnabled:    writeEnabled,
		LastSyncedBlock: uint64(lastSyncedBlock),
	}, nil
}

// PromoteAuthoritative bumps the head block to at least last_synced_block + blockOffset and enables writes.
func (s *Store) PromoteAuthoritative(ctx context.Context, blockOffset uint64) (uint64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var chainID, lastSynced int64
	if err := tx.QueryRow(ctx, `
		SELECT chain_id, last_synced_block FROM chain_meta WHERE id = 1 FOR UPDATE
	`).Scan(&chainID, &lastSynced); err != nil {
		return 0, err
	}

	var curHead int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(block_num), 0) FROM blocks`).Scan(&curHead); err != nil {
		return 0, err
	}

	base := max(curHead, lastSynced)
	newHead := uint64(base) + blockOffset
	if newHead <= uint64(curHead) {
		newHead = uint64(curHead) + 1
	}

	h := ComputeSyntheticBlockHash(uint64(chainID), newHead)
	if _, err := tx.Exec(ctx, `
		INSERT INTO blocks (block_num, block_hash, created_at) VALUES ($1, $2, now())
		ON CONFLICT (block_num) DO NOTHING
	`, int64(newHead), h.Bytes()); err != nil {
		return 0, err
	}

	if _, err := tx.Exec(ctx, `UPDATE chain_meta SET write_enabled = TRUE WHERE id = 1`); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return newHead, nil
}

func (s *Store) HeadBlock(ctx context.Context) (*BlockInfo, error) {
	var (
		num       int64
		hashBytes []byte
		ts        time.Time
	)
	err := s.pool.QueryRow(ctx, `
		SELECT block_num, block_hash, created_at FROM blocks ORDER BY block_num DESC LIMIT 1
	`).Scan(&num, &hashBytes, &ts)
	if err != nil {
		return nil, err
	}
	return &BlockInfo{
		Number:    uint64(num),
		Hash:      common.BytesToHash(hashBytes),
		Timestamp: uint64(ts.Unix()),
	}, nil
}

func (s *Store) GetBlock(ctx context.Context, num uint64) (*BlockInfo, error) {
	var (
		bnum      int64
		hashBytes []byte
		ts        time.Time
	)
	err := s.pool.QueryRow(ctx, `
		SELECT block_num, block_hash, created_at FROM blocks WHERE block_num = $1
	`, int64(num)).Scan(&bnum, &hashBytes, &ts)
	if errors.Is(err, pgx.ErrNoRows) {
		// Synthesize deterministic header for historical blocks <= sealed head if pruned/pre-cutover.
		meta, merr := s.GetMeta(ctx)
		if merr != nil {
			return nil, merr
		}
		head, herr := s.HeadBlock(ctx)
		if herr != nil {
			return nil, herr
		}
		if num > head.Number {
			return nil, nil
		}
		return &BlockInfo{
			Number:    num,
			Hash:      ComputeSyntheticBlockHash(meta.ChainID, num),
			Timestamp: head.Timestamp,
		}, nil
	}
	if err != nil {
		return nil, err
	}
	return &BlockInfo{
		Number:    uint64(bnum),
		Hash:      common.BytesToHash(hashBytes),
		Timestamp: uint64(ts.Unix()),
	}, nil
}

// SealNextBlock seals the current open block (head+1) by inserting a row into blocks
// when writes are enabled and at least interval has elapsed according to the DB clock.
// Uses a transaction-scoped advisory lock so multiple replicas coordinate safely.
func (s *Store) SealNextBlock(ctx context.Context, interval time.Duration) (bool, uint64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback(ctx)

	var gotLock bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, blockTickerAdvisoryLockID).Scan(&gotLock); err != nil {
		return false, 0, err
	}
	if !gotLock {
		return false, 0, nil
	}

	var chainID int64
	var writeEnabled bool
	if err := tx.QueryRow(ctx, `SELECT chain_id, write_enabled FROM chain_meta WHERE id = 1 FOR UPDATE`).Scan(&chainID, &writeEnabled); err != nil {
		return false, 0, err
	}
	if !writeEnabled {
		return false, 0, nil
	}

	var (
		lastNum int64
		due     bool
	)
	err = tx.QueryRow(ctx, `
		SELECT block_num, (now() - created_at) >= ($1::bigint * interval '1 microsecond')
		FROM blocks
		ORDER BY block_num DESC
		LIMIT 1
	`, interval.Microseconds()).Scan(&lastNum, &due)
	if err != nil {
		return false, 0, err
	}
	if !due {
		return false, uint64(lastNum), nil
	}

	nextNum := uint64(lastNum + 1)
	h := ComputeSyntheticBlockHash(uint64(chainID), nextNum)
	if _, err := tx.Exec(ctx, `INSERT INTO blocks (block_num, block_hash, created_at) VALUES ($1, $2, now())`, int64(nextNum), h.Bytes()); err != nil {
		return false, 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return false, 0, err
	}
	return true, nextNum, nil
}

// PruneOldHistory trims blocks/event_logs/tx_receipts older than retentionBlocks behind head.
func (s *Store) PruneOldHistory(ctx context.Context, retentionBlocks uint64) error {
	head, err := s.HeadBlock(ctx)
	if err != nil || head.Number <= retentionBlocks {
		return err
	}
	cutoff := int64(head.Number - retentionBlocks)
	if _, err := s.pool.Exec(ctx, `DELETE FROM event_logs WHERE block_num < $1`, cutoff); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM tx_receipts WHERE block_num < $1`, cutoff); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM blocks WHERE block_num < $1`, cutoff); err != nil {
		return err
	}
	return nil
}

// CompactTombstones removes stream_nodes tombstones older than retentionBlocks behind head
// using an O(K + R) two-region compaction (R18, R22, R23, R27):
//  1. Old region (created_block < cutoff): deletes tombstones and swap-and-pops only old live
//     tail rows (created_block < cutoff, idx >= oldLive) into freed slots (< oldLive), packing
//     all old live rows densely into [0, oldLive).
//  2. Recent region (created_block >= cutoff): shifts only the R recent rows created within the
//     horizon down to [oldLive, oldLive+R) preserving exact idx order.
//
// This guarantees every read at block B >= cutoff still sees a contiguous prefix [0, count(B))
// on the O(log N) fast path, while writing only O(tombstones + recent_1h_rows) rows (the initial
// oldLive count is an index-only scan over idx_stream_nodes_covering). Never runs while
// write_enabled=false; handles 1 randomly chosen eligible node per call with per-statement 5s
// statement_timeout and 2s lock_timeout (R28, R29, R30).
func (s *Store) CompactTombstones(ctx context.Context, retentionBlocks uint64) (int, error) {
	head, err := s.HeadBlock(ctx)
	if err != nil || head.Number <= retentionBlocks {
		return 0, err
	}
	cutoff := int64(head.Number - retentionBlocks)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var gotLock bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, blockTickerAdvisoryLockID+1).Scan(&gotLock); err != nil {
		return 0, err
	}
	if !gotLock {
		return 0, nil
	}

	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2000'`); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '5000'`); err != nil {
		return 0, err
	}

	// Lock chain_meta (canonical lock order) and skip during shadow mode (write_enabled=false) (R22).
	var writeEnabled bool
	if err := tx.QueryRow(ctx, `SELECT write_enabled FROM chain_meta WHERE id = 1 FOR UPDATE`).Scan(&writeEnabled); err != nil {
		return 0, err
	}
	if !writeEnabled {
		return 0, nil
	}

	// Pick at most 1 eligible node in random order so one bad node cannot starve others (R23, R29).
	var nodeAddr []byte
	err = tx.QueryRow(ctx, `
		SELECT node_address
		FROM stream_nodes
		WHERE removed_block IS NOT NULL
		GROUP BY node_address
		HAVING MAX(removed_block) < $1
		ORDER BY random()
		LIMIT 1
	`, cutoff).Scan(&nodeAddr)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	var oldLive int64
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM stream_nodes
		WHERE node_address = $1 AND removed_block IS NULL AND created_block < $2
	`, nodeAddr, cutoff).Scan(&oldLive); err != nil {
		return 0, err
	}

	// Collect old tombstone slots < oldLive (holes) and old live rows >= oldLive (oldTails).
	// Since all created_block < cutoff rows occupy a contiguous prefix before created_block >= cutoff,
	// len(holes) == len(oldTails) always holds.
	holeRows, err := tx.Query(ctx, `
		SELECT idx FROM stream_nodes
		WHERE node_address = $1 AND removed_block IS NOT NULL AND idx < $2
		ORDER BY idx ASC
	`, nodeAddr, oldLive)
	if err != nil {
		return 0, err
	}
	var holes []int64
	for holeRows.Next() {
		var h int64
		if err := holeRows.Scan(&h); err != nil {
			holeRows.Close()
			return 0, err
		}
		holes = append(holes, h)
	}
	holeRows.Close()
	if err := holeRows.Err(); err != nil {
		return 0, err
	}

	tailRows, err := tx.Query(ctx, `
		SELECT idx FROM stream_nodes
		WHERE node_address = $1 AND removed_block IS NULL AND created_block < $2 AND idx >= $3
		ORDER BY idx DESC
	`, nodeAddr, cutoff, oldLive)
	if err != nil {
		return 0, err
	}
	var oldTails []int64
	for tailRows.Next() {
		var ti int64
		if err := tailRows.Scan(&ti); err != nil {
			tailRows.Close()
			return 0, err
		}
		oldTails = append(oldTails, ti)
	}
	tailRows.Close()
	if err := tailRows.Err(); err != nil {
		return 0, err
	}

	if len(holes) != len(oldTails) {
		return 0, fmt.Errorf("stream_nodes invariant violation during compaction: holes=%d oldTails=%d", len(holes), len(oldTails))
	}

	// 1. Delete all tombstones (guaranteed older than cutoff by HAVING clause).
	if _, err := tx.Exec(ctx, `
		DELETE FROM stream_nodes WHERE node_address = $1 AND removed_block IS NOT NULL
	`, nodeAddr); err != nil {
		return 0, err
	}

	// 2. Pack old region [0, oldLive) via O(K) swap-and-pop of old live tail rows into freed holes.
	if len(holes) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE stream_nodes sn
			SET idx = m.new_idx
			FROM unnest($2::bigint[], $3::bigint[]) AS m(old_idx, new_idx)
			WHERE sn.node_address = $1 AND sn.idx = m.old_idx
		`, nodeAddr, oldTails, holes); err != nil {
			return 0, err
		}
	}

	// 3. Shift only the R recent rows (created_block >= cutoff, which all sit at idx >= oldLive)
	//    down to [oldLive, oldLive+R) preserving exact creation order (R27, R30).
	if _, err := tx.Exec(ctx, `
		WITH recent AS (
			SELECT idx AS old_idx, ($3::bigint + ROW_NUMBER() OVER (ORDER BY idx ASC) - 1) AS new_idx
			FROM stream_nodes
			WHERE node_address = $1 AND idx >= $3 AND created_block >= $2
		)
		UPDATE stream_nodes sn
		SET idx = -(r.new_idx + 1)
		FROM recent r
		WHERE sn.node_address = $1 AND sn.idx = r.old_idx AND r.old_idx <> r.new_idx
	`, nodeAddr, cutoff, oldLive); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE stream_nodes
		SET idx = (-idx) - 1
		WHERE node_address = $1 AND idx < 0
	`, nodeAddr); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return 1, nil
}

// --- Read Methods ---

func decodeAddresses(raw [][]byte) []common.Address {
	out := make([]common.Address, len(raw))
	for i, b := range raw {
		out[i] = common.BytesToAddress(b)
	}
	return out
}

func encodeAddresses(addrs []common.Address) [][]byte {
	out := make([][]byte, len(addrs))
	for i, a := range addrs {
		out[i] = a.Bytes()
	}
	return out
}

func (s *Store) effectiveBlockNum(ctx context.Context, blockNum uint64, isLatest bool) (uint64, error) {
	if !isLatest {
		return blockNum, nil
	}
	head, err := s.HeadBlock(ctx)
	if err != nil {
		return 0, err
	}
	return head.Number, nil
}

func (s *Store) IsStream(ctx context.Context, streamID [32]byte, blockNum uint64, isLatest bool) (bool, error) {
	effBlock, err := s.effectiveBlockNum(ctx, blockNum, isLatest)
	if err != nil {
		return false, err
	}
	var exists bool
	err = s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM streams WHERE stream_id = $1 AND created_block <= $2)
	`, streamID[:], int64(effBlock)).Scan(&exists)
	return exists, err
}

func (s *Store) GetStream(ctx context.Context, streamID [32]byte, blockNum uint64, isLatest bool) (river.Stream, error) {
	effBlock, err := s.effectiveBlockNum(ctx, blockNum, isLatest)
	if err != nil {
		return river.Stream{}, err
	}
	var (
		mbHash       []byte
		mbNum        int64
		reserved0    int64
		flags        int64
		nodeBytes    [][]byte
		createdBlock int64
	)
	err = s.pool.QueryRow(ctx, `
		SELECT last_miniblock_hash, last_miniblock_num, reserved0, flags, nodes, created_block
		FROM streams WHERE stream_id = $1
	`, streamID[:]).Scan(&mbHash, &mbNum, &reserved0, &flags, &nodeBytes, &createdBlock)
	if errors.Is(err, pgx.ErrNoRows) {
		return river.Stream{}, &RevertError{Reason: ErrNotFound}
	}
	if err != nil {
		return river.Stream{}, err
	}
	if uint64(createdBlock) > effBlock {
		return river.Stream{}, &RevertError{Reason: ErrNotFound}
	}

	var prevNodes [][]byte
	var prevRes0 int64
	herr := s.pool.QueryRow(ctx, `
		SELECT prev_nodes, prev_reserved0
		FROM stream_placement_history
		WHERE stream_id = $1 AND block_num > $2
		ORDER BY block_num ASC
		LIMIT 1
	`, streamID[:], int64(effBlock)).Scan(&prevNodes, &prevRes0)
	if herr == nil {
		nodeBytes = prevNodes
		reserved0 = prevRes0
	} else if !errors.Is(herr, pgx.ErrNoRows) {
		return river.Stream{}, herr
	}

	var hash32 [32]byte
	copy(hash32[:], mbHash)
	return river.Stream{
		LastMiniblockHash: hash32,
		LastMiniblockNum:  uint64(mbNum),
		Reserved0:         uint64(reserved0),
		Flags:             uint64(flags),
		Nodes:             decodeAddresses(nodeBytes),
	}, nil
}

func (s *Store) GetStreamWithGenesis(
	ctx context.Context,
	streamID [32]byte,
	blockNum uint64,
	isLatest bool,
) (river.Stream, [32]byte, []byte, error) {
	effBlock, err := s.effectiveBlockNum(ctx, blockNum, isLatest)
	if err != nil {
		return river.Stream{}, [32]byte{}, nil, err
	}
	var (
		mbHash       []byte
		mbNum        int64
		reserved0    int64
		flags        int64
		nodeBytes    [][]byte
		genHashBytes []byte
		genMB        []byte
		createdBlock int64
	)
	err = s.pool.QueryRow(ctx, `
		SELECT last_miniblock_hash, last_miniblock_num, reserved0, flags, nodes,
		       genesis_miniblock_hash, genesis_miniblock, created_block
		FROM streams WHERE stream_id = $1
	`, streamID[:]).Scan(&mbHash, &mbNum, &reserved0, &flags, &nodeBytes, &genHashBytes, &genMB, &createdBlock)
	if errors.Is(err, pgx.ErrNoRows) {
		return river.Stream{}, [32]byte{}, nil, &RevertError{Reason: ErrNotFound}
	}
	if err != nil {
		return river.Stream{}, [32]byte{}, nil, err
	}
	if uint64(createdBlock) > effBlock {
		return river.Stream{}, [32]byte{}, nil, &RevertError{Reason: ErrNotFound}
	}

	var hash32, genHash32 [32]byte
	copy(hash32[:], mbHash)
	copy(genHash32[:], genHashBytes)
	if genMB == nil {
		genMB = []byte{}
	}
	return river.Stream{
		LastMiniblockHash: hash32,
		LastMiniblockNum:  uint64(mbNum),
		Reserved0:         uint64(reserved0),
		Flags:             uint64(flags),
		Nodes:             decodeAddresses(nodeBytes),
	}, genHash32, genMB, nil
}

func (s *Store) GetStreamCount(ctx context.Context, blockNum uint64, isLatest bool) (uint64, error) {
	effBlock, err := s.effectiveBlockNum(ctx, blockNum, isLatest)
	if err != nil {
		return 0, err
	}
	var count int64
	// Streams are append-only and idx is densely monotonic with created_block.
	err = s.pool.QueryRow(ctx, `
		SELECT COALESCE(MAX(idx) + 1, 0) FROM streams WHERE created_block <= $1
	`, int64(effBlock)).Scan(&count)
	return uint64(count), err
}

func (s *Store) nodeHasTombstones(ctx context.Context, node common.Address) (bool, error) {
	var has bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM stream_nodes WHERE node_address = $1 AND removed_block IS NOT NULL)
	`, node.Bytes()).Scan(&has)
	return has, err
}

func (s *Store) GetStreamCountOnNode(ctx context.Context, node common.Address, blockNum uint64, isLatest bool) (uint64, error) {
	effBlock, err := s.effectiveBlockNum(ctx, blockNum, isLatest)
	if err != nil {
		return 0, err
	}
	hasTombstones, err := s.nodeHasTombstones(ctx, node)
	if err != nil {
		return 0, err
	}
	var count int64
	if !hasTombstones {
		err = s.pool.QueryRow(ctx, `
			SELECT COALESCE(MAX(idx) + 1, 0) FROM stream_nodes
			WHERE node_address = $1 AND created_block <= $2
		`, node.Bytes(), int64(effBlock)).Scan(&count)
		return uint64(count), err
	}
	err = s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM stream_nodes
		WHERE node_address = $1 AND created_block <= $2 AND (removed_block IS NULL OR removed_block > $2)
	`, node.Bytes(), int64(effBlock)).Scan(&count)
	return uint64(count), err
}

func (s *Store) GetPaginatedStreams(
	ctx context.Context,
	start, stop uint64,
	blockNum uint64,
	isLatest bool,
) ([]river.StreamWithId, bool, error) {
	effBlock, err := s.effectiveBlockNum(ctx, blockNum, isLatest)
	if err != nil {
		return nil, false, err
	}
	total, err := s.GetStreamCount(ctx, effBlock, false)
	if err != nil {
		return nil, false, err
	}
	lastPage := stop >= total
	if start >= total || stop <= start {
		return []river.StreamWithId{}, lastPage, nil
	}
	effectiveStop := min(stop, total)

	rows, err := s.pool.Query(ctx, `
		SELECT stream_id, last_miniblock_hash, last_miniblock_num, reserved0, flags, nodes
		FROM streams
		WHERE idx >= $1 AND idx < $2 AND created_block <= $3
		ORDER BY idx ASC
	`, int64(start), int64(effectiveStop), int64(effBlock))
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	out := make([]river.StreamWithId, 0, effectiveStop-start)
	for rows.Next() {
		var (
			idBytes, hashBytes []byte
			mbNum, res0, flags int64
			nodeBytes          [][]byte
		)
		if err := rows.Scan(&idBytes, &hashBytes, &mbNum, &res0, &flags, &nodeBytes); err != nil {
			return nil, false, err
		}
		var sid, mbh [32]byte
		copy(sid[:], idBytes)
		copy(mbh[:], hashBytes)
		out = append(out, river.StreamWithId{
			Id: sid,
			Stream: river.Stream{
				LastMiniblockHash: mbh,
				LastMiniblockNum:  uint64(mbNum),
				Reserved0:         uint64(res0),
				Flags:             uint64(flags),
				Nodes:             decodeAddresses(nodeBytes),
			},
		})
	}
	return out, lastPage, rows.Err()
}

func (s *Store) GetPaginatedStreamsOnNode(
	ctx context.Context,
	node common.Address,
	start, stop uint64,
	blockNum uint64,
	isLatest bool,
) ([]river.StreamWithId, error) {
	if stop <= start {
		return []river.StreamWithId{}, nil
	}
	effBlock, err := s.effectiveBlockNum(ctx, blockNum, isLatest)
	if err != nil {
		return nil, err
	}
	hasTombstones, err := s.nodeHasTombstones(ctx, node)
	if err != nil {
		return nil, err
	}

	var rows pgx.Rows
	if !hasTombstones {
		// Common case: zero removals on this node -> O(log N) primary-key range scan.
		rows, err = s.pool.Query(ctx, `
			SELECT st.stream_id, st.last_miniblock_hash, st.last_miniblock_num, st.reserved0, st.flags, st.nodes
			FROM stream_nodes sn
			JOIN streams st ON st.stream_id = sn.stream_id
			WHERE sn.node_address = $1 AND sn.idx >= $2 AND sn.idx < $3 AND sn.created_block <= $4
			ORDER BY sn.idx ASC
		`, node.Bytes(), int64(start), int64(stop), int64(effBlock))
	} else {
		// Tombstones exist: run OFFSET/LIMIT on stream_nodes alone via the covering index,
		// then join streams only for the returned page rows (R18).
		limit := stop - start
		rows, err = s.pool.Query(ctx, `
			WITH page AS (
				SELECT idx, stream_id
				FROM stream_nodes
				WHERE node_address = $1
				  AND created_block <= $2
				  AND (removed_block IS NULL OR removed_block > $2)
				ORDER BY idx ASC
				OFFSET $3 LIMIT $4
			)
			SELECT st.stream_id, st.last_miniblock_hash, st.last_miniblock_num, st.reserved0, st.flags, st.nodes
			FROM page p
			JOIN streams st ON st.stream_id = p.stream_id
			ORDER BY p.idx ASC
		`, node.Bytes(), int64(effBlock), int64(start), int64(limit))
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]river.StreamWithId, 0, min(stop-start, 5000))
	for rows.Next() {
		var (
			idBytes, hashBytes []byte
			mbNum, res0, flags int64
			nodeBytes          [][]byte
		)
		if err := rows.Scan(&idBytes, &hashBytes, &mbNum, &res0, &flags, &nodeBytes); err != nil {
			return nil, err
		}
		var sid, mbh [32]byte
		copy(sid[:], idBytes)
		copy(mbh[:], hashBytes)
		out = append(out, river.StreamWithId{
			Id: sid,
			Stream: river.Stream{
				LastMiniblockHash: mbh,
				LastMiniblockNum:  uint64(mbNum),
				Reserved0:         uint64(res0),
				Flags:             uint64(flags),
				Nodes:             decodeAddresses(nodeBytes),
			},
		})
	}
	return out, rows.Err()
}

func (s *Store) GetAllNodes(ctx context.Context) ([]river.Node, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT status, url, node_address, operator, permanent_index, comet_bft_pub_key
		FROM nodes ORDER BY seq ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]river.Node, 0, 32)
	for rows.Next() {
		var (
			status             int16
			url                string
			nodeBytes, opBytes []byte
			permIdx            int32
			pubKeyBytes        []byte
		)
		if err := rows.Scan(&status, &url, &nodeBytes, &opBytes, &permIdx, &pubKeyBytes); err != nil {
			return nil, err
		}
		var pk [32]byte
		copy(pk[:], pubKeyBytes)
		out = append(out, river.Node{
			Status:         uint8(status),
			Url:            url,
			NodeAddress:    common.BytesToAddress(nodeBytes),
			Operator:       common.BytesToAddress(opBytes),
			PermanentIndex: uint32(permIdx),
			CometBftPubKey: pk,
		})
	}
	return out, rows.Err()
}

func (s *Store) GetNode(ctx context.Context, addr common.Address) (river.Node, error) {
	var (
		status             int16
		url                string
		nodeBytes, opBytes []byte
		permIdx            int32
		pubKeyBytes        []byte
	)
	err := s.pool.QueryRow(ctx, `
		SELECT status, url, node_address, operator, permanent_index, comet_bft_pub_key
		FROM nodes WHERE node_address = $1
	`, addr.Bytes()).Scan(&status, &url, &nodeBytes, &opBytes, &permIdx, &pubKeyBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return river.Node{}, &RevertError{Reason: ErrNodeNotFound}
	}
	if err != nil {
		return river.Node{}, err
	}
	var pk [32]byte
	copy(pk[:], pubKeyBytes)
	return river.Node{
		Status:         uint8(status),
		Url:            url,
		NodeAddress:    common.BytesToAddress(nodeBytes),
		Operator:       common.BytesToAddress(opBytes),
		PermanentIndex: uint32(permIdx),
		CometBftPubKey: pk,
	}, nil
}

func (s *Store) IsNode(ctx context.Context, addr common.Address) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM nodes WHERE node_address = $1)`, addr.Bytes()).Scan(&exists)
	return exists, err
}

func (s *Store) GetNodeCount(ctx context.Context) (uint64, error) {
	var c int64
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM nodes`).Scan(&c)
	return uint64(c), err
}

func (s *Store) GetAllNodeAddresses(ctx context.Context) ([]common.Address, error) {
	rows, err := s.pool.Query(ctx, `SELECT node_address FROM nodes ORDER BY seq ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]common.Address, 0, 32)
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, common.BytesToAddress(b))
	}
	return out, rows.Err()
}

func (s *Store) IsOperator(ctx context.Context, addr common.Address) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM operators WHERE operator_address = $1)`, addr.Bytes()).Scan(&exists)
	return exists, err
}

func (s *Store) GetAllOperators(ctx context.Context) ([]common.Address, error) {
	rows, err := s.pool.Query(ctx, `SELECT operator_address FROM operators ORDER BY seq ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]common.Address, 0, 16)
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, common.BytesToAddress(b))
	}
	return out, rows.Err()
}

func (s *Store) GetAllConfiguration(ctx context.Context) ([]river.Setting, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT key, block_number, value FROM config_settings ORDER BY key ASC, block_number ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]river.Setting, 0, 32)
	for rows.Next() {
		var keyBytes, valBytes []byte
		var blk int64
		if err := rows.Scan(&keyBytes, &blk, &valBytes); err != nil {
			return nil, err
		}
		var k [32]byte
		copy(k[:], keyBytes)
		out = append(out, river.Setting{
			Key:         k,
			BlockNumber: uint64(blk),
			Value:       valBytes,
		})
	}
	return out, rows.Err()
}

func (s *Store) GetConfiguration(ctx context.Context, key [32]byte) ([]river.Setting, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT key, block_number, value FROM config_settings WHERE key = $1 ORDER BY block_number ASC
	`, key[:])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]river.Setting, 0, 4)
	for rows.Next() {
		var keyBytes, valBytes []byte
		var blk int64
		if err := rows.Scan(&keyBytes, &blk, &valBytes); err != nil {
			return nil, err
		}
		var k [32]byte
		copy(k[:], keyBytes)
		out = append(out, river.Setting{
			Key:         k,
			BlockNumber: uint64(blk),
			Value:       valBytes,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, &RevertError{Reason: ErrNotFound}
	}
	return out, nil
}

func (s *Store) ConfigurationExists(ctx context.Context, key [32]byte) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM config_settings WHERE key = $1)`, key[:]).Scan(&exists)
	return exists, err
}

func (s *Store) IsConfigurationManager(ctx context.Context, addr common.Address) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM config_managers WHERE manager_address = $1)`, addr.Bytes()).Scan(&exists)
	return exists, err
}

// GetNonce returns the pending nonce (including accepted open-block txs) when includePending=true,
// or the sealed nonce at head (excluding unsealed open-block txs) in a single snapshot query (R19, R25).
func (s *Store) GetNonce(ctx context.Context, addr common.Address, includePending bool) (uint64, error) {
	if includePending {
		var n int64
		err := s.pool.QueryRow(ctx, `SELECT nonce FROM nonces WHERE address = $1`, addr.Bytes()).Scan(&n)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return uint64(n), err
	}
	var sealedNonce int64
	err := s.pool.QueryRow(ctx, `
		SELECT GREATEST(
			0,
			COALESCE((SELECT nonce FROM nonces WHERE address = $1), 0) -
			(SELECT COUNT(*) FROM tx_receipts WHERE from_addr = $1 AND block_num > COALESCE((SELECT MAX(block_num) FROM blocks), 0))
		)
	`, addr.Bytes()).Scan(&sealedNonce)
	return uint64(sealedNonce), err
}

// GetReceipt returns the transaction receipt ONLY once its block has been sealed (block_num <= head).
func (s *Store) GetReceipt(ctx context.Context, txHash common.Hash) (*StoredReceipt, error) {
	head, err := s.HeadBlock(ctx)
	if err != nil {
		return nil, err
	}
	var (
		blockNum           int64
		blockHashBytes     []byte
		txIdx              int32
		fromBytes, toBytes []byte
		status             int16
		gasUsed            int64
		logsJSON           []byte
	)
	err = s.pool.QueryRow(ctx, `
		SELECT block_num, block_hash, tx_index, from_addr, to_addr, status, gas_used, logs_json
		FROM tx_receipts WHERE tx_hash = $1
	`, txHash.Bytes()).Scan(&blockNum, &blockHashBytes, &txIdx, &fromBytes, &toBytes, &status, &gasUsed, &logsJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if uint64(blockNum) > head.Number {
		return nil, nil
	}
	var logs []StoredLog
	if err := json.Unmarshal(logsJSON, &logs); err != nil {
		return nil, err
	}
	return &StoredReceipt{
		TxHash:    txHash,
		BlockNum:  uint64(blockNum),
		BlockHash: common.BytesToHash(blockHashBytes),
		TxIndex:   uint(txIdx),
		From:      common.BytesToAddress(fromBytes),
		To:        common.BytesToAddress(toBytes),
		Status:    uint64(status),
		GasUsed:   uint64(gasUsed),
		Logs:      logs,
	}, nil
}

func (s *Store) FilterLogs(
	ctx context.Context,
	fromBlock, toBlock uint64,
	addresses []common.Address,
	topics [][]common.Hash,
) ([]StoredLog, error) {
	head, err := s.HeadBlock(ctx)
	if err != nil {
		return nil, err
	}
	if toBlock > head.Number {
		toBlock = head.Number
	}
	if fromBlock > toBlock {
		return []StoredLog{}, nil
	}

	args := []any{int64(fromBlock), int64(toBlock)}
	where := "block_num >= $1 AND block_num <= $2"
	argIdx := 3

	if len(addresses) > 0 {
		addrBytes := make([][]byte, len(addresses))
		for i, a := range addresses {
			addrBytes[i] = a.Bytes()
		}
		where += fmt.Sprintf(" AND address = ANY($%d)", argIdx)
		args = append(args, addrBytes)
		argIdx++
	}

	topicCols := []string{"topic0", "topic1", "topic2"}
	for i := 0; i < len(topics) && i < len(topicCols); i++ {
		if len(topics[i]) == 0 {
			continue
		}
		tBytes := make([][]byte, len(topics[i]))
		for j, h := range topics[i] {
			tBytes[j] = h.Bytes()
		}
		where += fmt.Sprintf(" AND %s = ANY($%d)", topicCols[i], argIdx)
		args = append(args, tBytes)
		argIdx++
	}

	query := fmt.Sprintf(`
		SELECT block_num, tx_index, log_index, tx_hash, address, topic0, topic1, topic2, data
		FROM event_logs
		WHERE %s
		ORDER BY block_num ASC, log_index ASC
	`, where)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]StoredLog, 0, 64)
	for rows.Next() {
		var (
			bnum             int64
			txIdx, logIdx    int32
			txHashBytes      []byte
			addrBytes        []byte
			t0, t1, t2, data []byte
		)
		if err := rows.Scan(&bnum, &txIdx, &logIdx, &txHashBytes, &addrBytes, &t0, &t1, &t2, &data); err != nil {
			return nil, err
		}
		ts := []common.Hash{common.BytesToHash(t0)}
		if len(t1) > 0 {
			ts = append(ts, common.BytesToHash(t1))
		}
		if len(t2) > 0 {
			ts = append(ts, common.BytesToHash(t2))
		}
		out = append(out, StoredLog{
			BlockNum: uint64(bnum),
			TxIndex:  uint(txIdx),
			LogIndex: uint(logIdx),
			TxHash:   common.BytesToHash(txHashBytes),
			Address:  common.BytesToAddress(addrBytes),
			Topics:   ts,
			Data:     data,
		})
	}
	return out, rows.Err()
}

// --- Transactional Write Execution ---

// ExecuteSignedTx verifies signature + nonce, executes the decoded RiverRegistry write method
// into the current open pending block (head+1), persists event_logs & tx_receipt, and returns
// the tx hash. The block becomes visible to readers once SealNextBlock seals head+1 on the 2s cadence.
func (s *Store) ExecuteSignedTx(ctx context.Context, rawTxBytes []byte) (common.Hash, error) {
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(rawTxBytes); err != nil {
		return common.Hash{}, fmt.Errorf("invalid transaction RLP: %w", err)
	}
	txHash := tx.Hash()

	// Idempotent replay check (including already-accepted txs in the open block).
	var alreadyRecorded bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tx_receipts WHERE tx_hash = $1)`, txHash.Bytes()).Scan(&alreadyRecorded); err != nil {
		return common.Hash{}, err
	}
	if alreadyRecorded {
		return txHash, nil
	}

	meta, err := s.GetMeta(ctx)
	if err != nil {
		return common.Hash{}, err
	}
	if !meta.WriteEnabled {
		return common.Hash{}, errors.New("registry writes are disabled (shadow/read-only mode)")
	}

	signer := types.LatestSignerForChainID(new(big.Int).SetUint64(meta.ChainID))
	sender, err := types.Sender(signer, tx)
	if err != nil {
		return common.Hash{}, fmt.Errorf("invalid transaction signature: %w", err)
	}

	if tx.To() == nil || *tx.To() != meta.RegistryAddress {
		return common.Hash{}, fmt.Errorf("unsupported tx target address %v (expected %s)", tx.To(), meta.RegistryAddress.Hex())
	}

	calldata := tx.Data()
	if len(calldata) < 4 {
		return common.Hash{}, &RevertError{Reason: ErrBadArg}
	}
	var sel [4]byte
	copy(sel[:], calldata[:4])
	binding, ok := s.abis.Methods[sel]
	if !ok || binding.ReadOnly {
		return common.Hash{}, fmt.Errorf("unsupported write selector 0x%x", sel)
	}

	pgTx, err := s.pool.Begin(ctx)
	if err != nil {
		return common.Hash{}, err
	}
	defer pgTx.Rollback(ctx)

	// Serialize open-block writes and block sealing under row lock on chain_meta.
	var chainID int64
	var ownerBytes []byte
	var lastNodeIdx int32
	var writeEnabled bool
	if err := pgTx.QueryRow(ctx, `
		SELECT chain_id, owner_address, last_node_index, write_enabled
		FROM chain_meta WHERE id = 1 FOR UPDATE
	`).Scan(&chainID, &ownerBytes, &lastNodeIdx, &writeEnabled); err != nil {
		return common.Hash{}, err
	}
	if !writeEnabled {
		return common.Hash{}, errors.New("registry writes are disabled")
	}

	// Re-check idempotency inside lock.
	if err := pgTx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tx_receipts WHERE tx_hash = $1)`, txHash.Bytes()).Scan(&alreadyRecorded); err != nil {
		return common.Hash{}, err
	}
	if alreadyRecorded {
		return txHash, nil
	}

	// Check sender nonce.
	var curNonce int64
	err = pgTx.QueryRow(ctx, `SELECT nonce FROM nonces WHERE address = $1 FOR UPDATE`, sender.Bytes()).Scan(&curNonce)
	if errors.Is(err, pgx.ErrNoRows) {
		curNonce = 0
	} else if err != nil {
		return common.Hash{}, err
	}
	if tx.Nonce() < uint64(curNonce) {
		return common.Hash{}, fmt.Errorf("nonce too low: got %d, want %d", tx.Nonce(), curNonce)
	}
	if tx.Nonce() > uint64(curNonce) {
		return common.Hash{}, fmt.Errorf("nonce too high: got %d, want %d", tx.Nonce(), curNonce)
	}

	// Write into the open pending block (sealedHead + 1); do NOT insert into blocks yet.
	var sealedHead int64
	if err := pgTx.QueryRow(ctx, `SELECT COALESCE(MAX(block_num), 0) FROM blocks`).Scan(&sealedHead); err != nil {
		return common.Hash{}, err
	}
	openBlockNum := uint64(sealedHead + 1)
	openBlockHash := ComputeSyntheticBlockHash(uint64(chainID), openBlockNum)

	var txIndex int32
	if err := pgTx.QueryRow(ctx, `SELECT COALESCE(MAX(tx_index) + 1, 0) FROM tx_receipts WHERE block_num = $1`, int64(openBlockNum)).Scan(&txIndex); err != nil {
		return common.Hash{}, err
	}
	var baseLogIndex int32
	if err := pgTx.QueryRow(ctx, `SELECT COALESCE(MAX(log_index) + 1, 0) FROM event_logs WHERE block_num = $1`, int64(openBlockNum)).Scan(&baseLogIndex); err != nil {
		return common.Hash{}, err
	}

	// On Solidity revert, rollback the SQL transaction and return the RevertError directly
	// without advancing sender nonce (matching go-ethereum EstimateGas/txpool rejection behavior).
	ownerAddr := common.BytesToAddress(ownerBytes)
	emittedLogs, execErr := s.execWriteMethodTx(ctx, pgTx, binding, calldata[4:], sender, ownerAddr, meta.RegistryAddress, openBlockNum, uint32(lastNodeIdx))
	if execErr != nil {
		return common.Hash{}, execErr
	}

	// Advance sender nonce.
	if _, err := pgTx.Exec(ctx, `
		INSERT INTO nonces (address, nonce) VALUES ($1, $2)
		ON CONFLICT (address) DO UPDATE SET nonce = EXCLUDED.nonce
	`, sender.Bytes(), int64(curNonce+1)); err != nil {
		return common.Hash{}, err
	}

	storedLogs := make([]StoredLog, len(emittedLogs))
	for i, l := range emittedLogs {
		var t1, t2 []byte
		topics := []common.Hash{l.Topic0}
		if l.Topic1 != nil {
			t1 = l.Topic1.Bytes()
			topics = append(topics, *l.Topic1)
		}
		if l.Topic2 != nil {
			t2 = l.Topic2.Bytes()
			topics = append(topics, *l.Topic2)
		}
		logIdx := baseLogIndex + int32(i)
		if _, err := pgTx.Exec(ctx, `
			INSERT INTO event_logs (block_num, tx_index, log_index, tx_hash, address, topic0, topic1, topic2, data)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		`, int64(openBlockNum), txIndex, logIdx, txHash.Bytes(), l.Address.Bytes(), l.Topic0.Bytes(), t1, t2, l.Data); err != nil {
			return common.Hash{}, err
		}
		storedLogs[i] = StoredLog{
			BlockNum: openBlockNum,
			TxIndex:  uint(txIndex),
			LogIndex: uint(logIdx),
			TxHash:   txHash,
			Address:  l.Address,
			Topics:   topics,
			Data:     l.Data,
		}
	}

	logsJSON, err := json.Marshal(storedLogs)
	if err != nil {
		return common.Hash{}, err
	}
	if _, err := pgTx.Exec(ctx, `
		INSERT INTO tx_receipts (tx_hash, block_num, block_hash, tx_index, from_addr, to_addr, status, gas_used, logs_json)
		VALUES ($1, $2, $3, $4, $5, $6, 1, 21000, $7)
	`, txHash.Bytes(), int64(openBlockNum), openBlockHash.Bytes(), txIndex, sender.Bytes(), meta.RegistryAddress.Bytes(), logsJSON); err != nil {
		return common.Hash{}, err
	}

	if err := pgTx.Commit(ctx); err != nil {
		return common.Hash{}, err
	}
	return txHash, nil
}

func (s *Store) requireNodeTx(ctx context.Context, tx pgx.Tx, addr common.Address) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM nodes WHERE node_address = $1)`, addr.Bytes()).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return &RevertError{Reason: ErrNodeNotFound}
	}
	return nil
}

func (s *Store) requireOperatorTx(ctx context.Context, tx pgx.Tx, addr common.Address) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM operators WHERE operator_address = $1)`, addr.Bytes()).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return &RevertError{Reason: ErrOperatorNotFound}
	}
	return nil
}

func (s *Store) requireConfigManagerTx(ctx context.Context, tx pgx.Tx, addr common.Address) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM config_managers WHERE manager_address = $1)`, addr.Bytes()).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return &RevertError{Reason: ErrBadAuth}
	}
	return nil
}

func addStreamNodeTx(ctx context.Context, tx pgx.Tx, node common.Address, streamID [32]byte, blockNum uint64) error {
	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM stream_nodes WHERE node_address = $1 AND stream_id = $2 AND removed_block IS NULL)
	`, node.Bytes(), streamID[:]).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	var nextIdx int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(idx) + 1, 0) FROM stream_nodes WHERE node_address = $1
	`, node.Bytes()).Scan(&nextIdx); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO stream_nodes (node_address, idx, stream_id, created_block, removed_block)
		VALUES ($1, $2, $3, $4, NULL)
	`, node.Bytes(), nextIdx, streamID[:], int64(blockNum))
	return err
}

// removeStreamNodeTx marks the active row with removed_block = blockNum so historical
// blockNum snapshots stay immutable (never mutating idx of remaining rows).
func removeStreamNodeTx(ctx context.Context, tx pgx.Tx, node common.Address, streamID [32]byte, blockNum uint64) error {
	_, err := tx.Exec(ctx, `
		UPDATE stream_nodes
		SET removed_block = $1
		WHERE node_address = $2 AND stream_id = $3 AND removed_block IS NULL
	`, int64(blockNum), node.Bytes(), streamID[:])
	return err
}

func calcReserved0(cur uint64, replFactor uint8) uint64 {
	return (cur &^ streamReplFactorMask) | (uint64(replFactor) & streamReplFactorMask)
}

func isValidNodeStatusTransition(from, to uint8) bool {
	switch from {
	case river.NodeStatus_NotInitialized:
		return true
	case river.NodeStatus_RemoteOnly:
		return to == river.NodeStatus_Operational || to == river.NodeStatus_Failed || to == river.NodeStatus_Departing
	case river.NodeStatus_Operational:
		return to == river.NodeStatus_Failed || to == river.NodeStatus_Departing
	case river.NodeStatus_Departing:
		return to == river.NodeStatus_Failed || to == river.NodeStatus_Deleted
	case river.NodeStatus_Failed:
		return to == river.NodeStatus_Deleted
	default:
		return false
	}
}

func (s *Store) execWriteMethodTx(
	ctx context.Context,
	tx pgx.Tx,
	binding *MethodBinding,
	argsData []byte,
	sender common.Address,
	ownerAddr common.Address,
	contractAddr common.Address,
	blockNum uint64,
	lastNodeIdx uint32,
) ([]EventLog, error) {
	vals, err := binding.Method.Inputs.Unpack(argsData)
	if err != nil {
		return nil, &RevertError{Reason: ErrBadArg}
	}

	switch binding.Method.Name {
	case "allocateStream":
		if err := s.requireNodeTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		streamID := vals[0].([32]byte)
		nodes := vals[1].([]common.Address)
		genHash := vals[2].([32]byte)
		genMB := vals[3].([]byte)

		if len(nodes) == 0 {
			return nil, &RevertError{Reason: ErrBadArg}
		}
		for _, n := range nodes {
			if err := s.requireNodeTx(ctx, tx, n); err != nil {
				return nil, err
			}
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM streams WHERE stream_id = $1)`, streamID[:]).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, &RevertError{Reason: ErrAlreadyExists}
		}

		var nextIdx int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(idx) + 1, 0) FROM streams`).Scan(&nextIdx); err != nil {
			return nil, err
		}
		res0 := calcReserved0(0, uint8(len(nodes)))
		if _, err := tx.Exec(ctx, `
			INSERT INTO streams (idx, stream_id, last_miniblock_hash, last_miniblock_num, reserved0, flags, nodes, genesis_miniblock_hash, genesis_miniblock, created_block, updated_block)
			VALUES ($1, $2, $3, 0, $4, 0, $5, $6, $7, $8, $8)
		`, nextIdx, streamID[:], genHash[:], int64(res0), encodeAddresses(nodes), genHash[:], genMB, int64(blockNum)); err != nil {
			return nil, err
		}
		for _, n := range nodes {
			if err := addStreamNodeTx(ctx, tx, n, streamID, blockNum); err != nil {
				return nil, err
			}
		}

		st := river.Stream{
			LastMiniblockHash: genHash,
			LastMiniblockNum:  0,
			Reserved0:         res0,
			Flags:             0,
			Nodes:             nodes,
		}
		inner, err := s.abis.PackStreamIDAndStream(streamID, st)
		if err != nil {
			return nil, err
		}
		ev, err := s.abis.MakeStreamUpdatedLog(contractAddr, river.StreamUpdatedEventTypeAllocate, inner)
		if err != nil {
			return nil, err
		}
		return []EventLog{ev}, nil

	case "addStream":
		if err := s.requireNodeTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		streamID := vals[0].([32]byte)
		genHash := vals[1].([32]byte)
		var st river.Stream
		if err := convertABIValue(vals[2], &st); err != nil {
			return nil, &RevertError{Reason: ErrBadArg}
		}
		if len(st.Nodes) == 0 {
			return nil, &RevertError{Reason: ErrBadArg}
		}
		for _, n := range st.Nodes {
			if err := s.requireNodeTx(ctx, tx, n); err != nil {
				return nil, err
			}
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM streams WHERE stream_id = $1)`, streamID[:]).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, &RevertError{Reason: ErrAlreadyExists}
		}

		var nextIdx int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(idx) + 1, 0) FROM streams`).Scan(&nextIdx); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO streams (idx, stream_id, last_miniblock_hash, last_miniblock_num, reserved0, flags, nodes, genesis_miniblock_hash, genesis_miniblock, created_block, updated_block)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULL, $9, $9)
		`, nextIdx, streamID[:], st.LastMiniblockHash[:], int64(st.LastMiniblockNum), int64(st.Reserved0), int64(st.Flags), encodeAddresses(st.Nodes), genHash[:], int64(blockNum)); err != nil {
			return nil, err
		}
		for _, n := range st.Nodes {
			if err := addStreamNodeTx(ctx, tx, n, streamID, blockNum); err != nil {
				return nil, err
			}
		}
		inner, err := s.abis.PackStreamIDAndStream(streamID, st)
		if err != nil {
			return nil, err
		}
		ev, err := s.abis.MakeStreamUpdatedLog(contractAddr, river.StreamUpdatedEventTypeCreate, inner)
		if err != nil {
			return nil, err
		}
		return []EventLog{ev}, nil

	case "setStreamLastMiniblockBatch":
		if err := s.requireNodeTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		var mbs []river.SetMiniblock
		if err := convertABIValue(vals[0], &mbs); err != nil {
			return nil, &RevertError{Reason: ErrBadArg}
		}
		if len(mbs) == 0 {
			return nil, &RevertError{Reason: ErrBadArg}
		}

		var logs []EventLog
		succeeded := make([]river.SetMiniblock, 0, len(mbs))

		for _, mb := range mbs {
			var (
				curHashBytes []byte
				curNum       int64
				curFlags     int64
			)
			err := tx.QueryRow(ctx, `
				SELECT last_miniblock_hash, last_miniblock_num, flags
				FROM streams WHERE stream_id = $1 FOR UPDATE
			`, mb.StreamId[:]).Scan(&curHashBytes, &curNum, &curFlags)
			if errors.Is(err, pgx.ErrNoRows) {
				ev, err := s.abis.MakeStreamLastMiniblockUpdateFailedLog(contractAddr, mb.StreamId, mb.LastMiniblockHash, mb.LastMiniblockNum, ErrNotFound)
				if err != nil {
					return nil, err
				}
				logs = append(logs, ev)
				continue
			}
			if err != nil {
				return nil, err
			}

			if (uint64(curFlags) & river.StreamFlagSealed) != 0 {
				ev, err := s.abis.MakeStreamLastMiniblockUpdateFailedLog(contractAddr, mb.StreamId, mb.LastMiniblockHash, mb.LastMiniblockNum, ErrStreamSealed)
				if err != nil {
					return nil, err
				}
				logs = append(logs, ev)
				continue
			}

			var curHash [32]byte
			copy(curHash[:], curHashBytes)
			if uint64(curNum)+1 != mb.LastMiniblockNum || curHash != mb.PrevMiniBlockHash {
				ev, err := s.abis.MakeStreamLastMiniblockUpdateFailedLog(contractAddr, mb.StreamId, mb.LastMiniblockHash, mb.LastMiniblockNum, ErrBadArg)
				if err != nil {
					return nil, err
				}
				logs = append(logs, ev)
				continue
			}

			newFlags := uint64(curFlags)
			if mb.IsSealed {
				newFlags |= river.StreamFlagSealed
			}
			if curNum == 0 {
				_, err = tx.Exec(ctx, `
					UPDATE streams
					SET last_miniblock_hash = $1, last_miniblock_num = $2, flags = $3, genesis_miniblock = NULL, updated_block = $4
					WHERE stream_id = $5
				`, mb.LastMiniblockHash[:], int64(mb.LastMiniblockNum), int64(newFlags), int64(blockNum), mb.StreamId[:])
			} else {
				_, err = tx.Exec(ctx, `
					UPDATE streams
					SET last_miniblock_hash = $1, last_miniblock_num = $2, flags = $3, updated_block = $4
					WHERE stream_id = $5
				`, mb.LastMiniblockHash[:], int64(mb.LastMiniblockNum), int64(newFlags), int64(blockNum), mb.StreamId[:])
			}
			if err != nil {
				return nil, err
			}
			succeeded = append(succeeded, mb)
		}

		inner, err := s.abis.PackSetMiniblockSlice(succeeded)
		if err != nil {
			return nil, err
		}
		ev, err := s.abis.MakeStreamUpdatedLog(contractAddr, river.StreamUpdatedEventTypeLastMiniblockBatchUpdated, inner)
		if err != nil {
			return nil, err
		}
		logs = append(logs, ev)
		return logs, nil

	case "placeStreamOnNode":
		if err := s.requireNodeTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		streamID := vals[0].([32]byte)
		nodeAddr := vals[1].(common.Address)

		var (
			mbHashBytes        []byte
			mbNum, res0, flags int64
			nodeBytes          [][]byte
		)
		err := tx.QueryRow(ctx, `
			SELECT last_miniblock_hash, last_miniblock_num, reserved0, flags, nodes
			FROM streams WHERE stream_id = $1 FOR UPDATE
		`, streamID[:]).Scan(&mbHashBytes, &mbNum, &res0, &flags, &nodeBytes)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &RevertError{Reason: ErrNotFound}
		}
		if err != nil {
			return nil, err
		}
		nodes := decodeAddresses(nodeBytes)
		for _, n := range nodes {
			if n == nodeAddr {
				return nil, &RevertError{Reason: ErrAlreadyExists}
			}
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO stream_placement_history (stream_id, block_num, prev_nodes, prev_reserved0)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (stream_id, block_num) DO NOTHING
		`, streamID[:], int64(blockNum), nodeBytes, res0); err != nil {
			return nil, err
		}

		nodes = append(nodes, nodeAddr)
		newRes0 := calcReserved0(uint64(res0), uint8(len(nodes)))
		if _, err := tx.Exec(ctx, `
			UPDATE streams SET nodes = $1, reserved0 = $2, updated_block = $3 WHERE stream_id = $4
		`, encodeAddresses(nodes), int64(newRes0), int64(blockNum), streamID[:]); err != nil {
			return nil, err
		}
		if err := addStreamNodeTx(ctx, tx, nodeAddr, streamID, blockNum); err != nil {
			return nil, err
		}

		var mbh [32]byte
		copy(mbh[:], mbHashBytes)
		st := river.Stream{
			LastMiniblockHash: mbh,
			LastMiniblockNum:  uint64(mbNum),
			Reserved0:         newRes0,
			Flags:             uint64(flags),
			Nodes:             nodes,
		}
		inner, err := s.abis.PackStreamIDAndStream(streamID, st)
		if err != nil {
			return nil, err
		}
		ev, err := s.abis.MakeStreamUpdatedLog(contractAddr, river.StreamUpdatedEventTypePlacementUpdated, inner)
		if err != nil {
			return nil, err
		}
		return []EventLog{ev}, nil

	case "removeStreamFromNode":
		if err := s.requireNodeTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		streamID := vals[0].([32]byte)
		nodeAddr := vals[1].(common.Address)

		var (
			mbHashBytes        []byte
			mbNum, res0, flags int64
			nodeBytes          [][]byte
		)
		err := tx.QueryRow(ctx, `
			SELECT last_miniblock_hash, last_miniblock_num, reserved0, flags, nodes
			FROM streams WHERE stream_id = $1 FOR UPDATE
		`, streamID[:]).Scan(&mbHashBytes, &mbNum, &res0, &flags, &nodeBytes)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &RevertError{Reason: ErrNotFound}
		}
		if err != nil {
			return nil, err
		}
		nodes := decodeAddresses(nodeBytes)
		foundIdx := -1
		for i, n := range nodes {
			if n == nodeAddr {
				foundIdx = i
				break
			}
		}
		if foundIdx < 0 {
			return nil, &RevertError{Reason: ErrNodeNotFound}
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO stream_placement_history (stream_id, block_num, prev_nodes, prev_reserved0)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (stream_id, block_num) DO NOTHING
		`, streamID[:], int64(blockNum), nodeBytes, res0); err != nil {
			return nil, err
		}

		nodes[foundIdx] = nodes[len(nodes)-1]
		nodes = nodes[:len(nodes)-1]
		newRes0 := calcReserved0(uint64(res0), uint8(len(nodes)))
		if _, err := tx.Exec(ctx, `
			UPDATE streams SET nodes = $1, reserved0 = $2, updated_block = $3 WHERE stream_id = $4
		`, encodeAddresses(nodes), int64(newRes0), int64(blockNum), streamID[:]); err != nil {
			return nil, err
		}
		if err := removeStreamNodeTx(ctx, tx, nodeAddr, streamID, blockNum); err != nil {
			return nil, err
		}

		var mbh [32]byte
		copy(mbh[:], mbHashBytes)
		st := river.Stream{
			LastMiniblockHash: mbh,
			LastMiniblockNum:  uint64(mbNum),
			Reserved0:         newRes0,
			Flags:             uint64(flags),
			Nodes:             nodes,
		}
		inner, err := s.abis.PackStreamIDAndStream(streamID, st)
		if err != nil {
			return nil, err
		}
		ev, err := s.abis.MakeStreamUpdatedLog(contractAddr, river.StreamUpdatedEventTypePlacementUpdated, inner)
		if err != nil {
			return nil, err
		}
		return []EventLog{ev}, nil

	case "setStreamReplicationFactor":
		if err := s.requireConfigManagerTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		var reqs []river.SetStreamReplicationFactor
		if err := convertABIValue(vals[0], &reqs); err != nil {
			return nil, &RevertError{Reason: ErrBadArg}
		}
		if len(reqs) == 0 {
			return nil, &RevertError{Reason: ErrBadArg}
		}
		var logs []EventLog
		for _, req := range reqs {
			if req.ReplicationFactor == 0 || int(req.ReplicationFactor) > len(req.Nodes) {
				return nil, &RevertError{Reason: ErrBadArg}
			}
			var (
				mbHashBytes        []byte
				mbNum, res0, flags int64
				oldNodeBytes       [][]byte
			)
			err := tx.QueryRow(ctx, `
				SELECT last_miniblock_hash, last_miniblock_num, reserved0, flags, nodes
				FROM streams WHERE stream_id = $1 FOR UPDATE
			`, req.StreamId[:]).Scan(&mbHashBytes, &mbNum, &res0, &flags, &oldNodeBytes)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, &RevertError{Reason: ErrNotFound}
			}
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO stream_placement_history (stream_id, block_num, prev_nodes, prev_reserved0)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (stream_id, block_num) DO NOTHING
			`, req.StreamId[:], int64(blockNum), oldNodeBytes, res0); err != nil {
				return nil, err
			}

			for _, oldN := range decodeAddresses(oldNodeBytes) {
				if err := removeStreamNodeTx(ctx, tx, oldN, req.StreamId, blockNum); err != nil {
					return nil, err
				}
			}
			for _, newN := range req.Nodes {
				if err := addStreamNodeTx(ctx, tx, newN, req.StreamId, blockNum); err != nil {
					return nil, err
				}
			}
			newRes0 := calcReserved0(uint64(res0), req.ReplicationFactor)
			if _, err := tx.Exec(ctx, `
				UPDATE streams SET nodes = $1, reserved0 = $2, updated_block = $3 WHERE stream_id = $4
			`, encodeAddresses(req.Nodes), int64(newRes0), int64(blockNum), req.StreamId[:]); err != nil {
				return nil, err
			}

			var mbh [32]byte
			copy(mbh[:], mbHashBytes)
			st := river.Stream{
				LastMiniblockHash: mbh,
				LastMiniblockNum:  uint64(mbNum),
				Reserved0:         newRes0,
				Flags:             uint64(flags),
				Nodes:             req.Nodes,
			}
			inner, err := s.abis.PackStreamIDAndStream(req.StreamId, st)
			if err != nil {
				return nil, err
			}
			ev, err := s.abis.MakeStreamUpdatedLog(contractAddr, river.StreamUpdatedEventTypePlacementUpdated, inner)
			if err != nil {
				return nil, err
			}
			logs = append(logs, ev)
		}
		return logs, nil

	case "registerNode":
		if err := s.requireOperatorTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		nodeAddr := vals[0].(common.Address)
		url := vals[1].(string)
		status := vals[2].(uint8)
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM nodes WHERE node_address = $1)`, nodeAddr.Bytes()).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, &RevertError{Reason: ErrAlreadyExists}
		}
		var permIdx uint32
		if lastNodeIdx > 0 {
			permIdx = lastNodeIdx + 1
			if _, err := tx.Exec(ctx, `UPDATE chain_meta SET last_node_index = $1 WHERE id = 1`, int32(permIdx)); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO nodes (node_address, operator, url, status, permanent_index)
			VALUES ($1, $2, $3, $4, $5)
		`, nodeAddr.Bytes(), sender.Bytes(), url, int16(status), int32(permIdx)); err != nil {
			return nil, err
		}
		ev, err := s.abis.MakeNodeAddedLog(contractAddr, nodeAddr, sender, url, status)
		if err != nil {
			return nil, err
		}
		return []EventLog{ev}, nil

	case "updateNodeStatus":
		if err := s.requireOperatorTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		nodeAddr := vals[0].(common.Address)
		newStatus := vals[1].(uint8)
		var curStatus int16
		var opBytes []byte
		err := tx.QueryRow(ctx, `SELECT status, operator FROM nodes WHERE node_address = $1 FOR UPDATE`, nodeAddr.Bytes()).Scan(&curStatus, &opBytes)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &RevertError{Reason: ErrNodeNotFound}
		}
		if err != nil {
			return nil, err
		}
		if common.BytesToAddress(opBytes) != sender {
			return nil, &RevertError{Reason: ErrBadAuth}
		}
		if !isValidNodeStatusTransition(uint8(curStatus), newStatus) {
			return nil, &RevertError{Reason: ErrNodeStateNotAllowed}
		}
		if _, err := tx.Exec(ctx, `UPDATE nodes SET status = $1 WHERE node_address = $2`, int16(newStatus), nodeAddr.Bytes()); err != nil {
			return nil, err
		}
		ev, err := s.abis.MakeNodeStatusUpdatedLog(contractAddr, nodeAddr, newStatus)
		if err != nil {
			return nil, err
		}
		return []EventLog{ev}, nil

	case "updateNodeUrl":
		if err := s.requireOperatorTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		nodeAddr := vals[0].(common.Address)
		newURL := vals[1].(string)
		var opBytes []byte
		err := tx.QueryRow(ctx, `SELECT operator FROM nodes WHERE node_address = $1 FOR UPDATE`, nodeAddr.Bytes()).Scan(&opBytes)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &RevertError{Reason: ErrNodeNotFound}
		}
		if err != nil {
			return nil, err
		}
		if common.BytesToAddress(opBytes) != sender {
			return nil, &RevertError{Reason: ErrBadAuth}
		}
		if _, err := tx.Exec(ctx, `UPDATE nodes SET url = $1 WHERE node_address = $2`, newURL, nodeAddr.Bytes()); err != nil {
			return nil, err
		}
		ev, err := s.abis.MakeNodeUrlUpdatedLog(contractAddr, nodeAddr, newURL)
		if err != nil {
			return nil, err
		}
		return []EventLog{ev}, nil

	case "removeNode":
		nodeAddr := vals[0].(common.Address)
		var curStatus int16
		var opBytes []byte
		err := tx.QueryRow(ctx, `SELECT status, operator FROM nodes WHERE node_address = $1 FOR UPDATE`, nodeAddr.Bytes()).Scan(&curStatus, &opBytes)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &RevertError{Reason: ErrNodeNotFound}
		}
		if err != nil {
			return nil, err
		}
		if common.BytesToAddress(opBytes) != sender {
			return nil, &RevertError{Reason: ErrBadAuth}
		}
		if uint8(curStatus) != river.NodeStatus_Deleted {
			return nil, &RevertError{Reason: ErrNodeStateNotAllowed}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM nodes WHERE node_address = $1`, nodeAddr.Bytes()); err != nil {
			return nil, err
		}
		return []EventLog{s.abis.MakeNodeRemovedLog(contractAddr, nodeAddr)}, nil

	case "setNodeCometBftPubKey":
		nodeAddr := vals[0].(common.Address)
		pubKey := vals[1].([32]byte)
		if err := s.requireNodeTx(ctx, tx, nodeAddr); err != nil {
			return nil, err
		}
		if sender != nodeAddr {
			return nil, &RevertError{Reason: ErrBadAuth}
		}
		if _, err := tx.Exec(ctx, `UPDATE nodes SET comet_bft_pub_key = $1 WHERE node_address = $2`, pubKey[:], nodeAddr.Bytes()); err != nil {
			return nil, err
		}
		ev, err := s.abis.MakeNodeCometBftPubKeyUpdatedLog(contractAddr, nodeAddr, pubKey)
		if err != nil {
			return nil, err
		}
		return []EventLog{ev}, nil

	case "approveOperator":
		if sender != ownerAddr {
			return nil, &RevertError{Reason: ErrBadAuth}
		}
		opAddr := vals[0].(common.Address)
		tag, err := tx.Exec(ctx, `INSERT INTO operators (operator_address) VALUES ($1) ON CONFLICT DO NOTHING`, opAddr.Bytes())
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, &RevertError{Reason: ErrAlreadyExists}
		}
		return []EventLog{s.abis.MakeOperatorLog(contractAddr, s.abis.TopicOperatorAdded, opAddr)}, nil

	case "removeOperator":
		if sender != ownerAddr {
			return nil, &RevertError{Reason: ErrBadAuth}
		}
		opAddr := vals[0].(common.Address)
		var nodeCount int64
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM nodes WHERE operator = $1`, opAddr.Bytes()).Scan(&nodeCount); err != nil {
			return nil, err
		}
		if nodeCount > 0 {
			return nil, &RevertError{Reason: ErrOutOfBounds}
		}
		tag, err := tx.Exec(ctx, `DELETE FROM operators WHERE operator_address = $1`, opAddr.Bytes())
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, &RevertError{Reason: ErrOperatorNotFound}
		}
		return []EventLog{s.abis.MakeOperatorLog(contractAddr, s.abis.TopicOperatorRemoved, opAddr)}, nil

	case "approveConfigurationManager":
		if sender != ownerAddr {
			return nil, &RevertError{Reason: ErrBadAuth}
		}
		mgr := vals[0].(common.Address)
		tag, err := tx.Exec(ctx, `INSERT INTO config_managers (manager_address) VALUES ($1) ON CONFLICT DO NOTHING`, mgr.Bytes())
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, &RevertError{Reason: ErrAlreadyExists}
		}
		return []EventLog{s.abis.MakeConfigManagerLog(contractAddr, s.abis.TopicConfigurationManagerAdded, mgr)}, nil

	case "removeConfigurationManager":
		if sender != ownerAddr {
			return nil, &RevertError{Reason: ErrBadAuth}
		}
		mgr := vals[0].(common.Address)
		tag, err := tx.Exec(ctx, `DELETE FROM config_managers WHERE manager_address = $1`, mgr.Bytes())
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, &RevertError{Reason: ErrNotFound}
		}
		return []EventLog{s.abis.MakeConfigManagerLog(contractAddr, s.abis.TopicConfigurationManagerRemoved, mgr)}, nil

	case "setConfiguration":
		if err := s.requireConfigManagerTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		key := vals[0].([32]byte)
		cfgBlock := vals[1].(uint64)
		val := vals[2].([]byte)
		if _, err := tx.Exec(ctx, `
			INSERT INTO config_settings (key, block_number, value) VALUES ($1, $2, $3)
			ON CONFLICT (key, block_number) DO UPDATE SET value = EXCLUDED.value
		`, key[:], int64(cfgBlock), val); err != nil {
			return nil, err
		}
		ev, err := s.abis.MakeConfigurationChangedLog(contractAddr, key, cfgBlock, val, false)
		if err != nil {
			return nil, err
		}
		return []EventLog{ev}, nil

	case "deleteConfiguration":
		if err := s.requireConfigManagerTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		key := vals[0].([32]byte)
		tag, err := tx.Exec(ctx, `DELETE FROM config_settings WHERE key = $1`, key[:])
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, &RevertError{Reason: ErrNotFound}
		}
		ev, err := s.abis.MakeConfigurationChangedLog(contractAddr, key, ^uint64(0), []byte{}, true)
		if err != nil {
			return nil, err
		}
		return []EventLog{ev}, nil

	case "deleteConfigurationOnBlock":
		if err := s.requireConfigManagerTx(ctx, tx, sender); err != nil {
			return nil, err
		}
		key := vals[0].([32]byte)
		cfgBlock := vals[1].(uint64)
		tag, err := tx.Exec(ctx, `DELETE FROM config_settings WHERE key = $1 AND block_number = $2`, key[:], int64(cfgBlock))
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, &RevertError{Reason: ErrNotFound}
		}
		ev, err := s.abis.MakeConfigurationChangedLog(contractAddr, key, cfgBlock, []byte{}, true)
		if err != nil {
			return nil, err
		}
		return []EventLog{ev}, nil

	default:
		return nil, fmt.Errorf("write method %s not implemented", binding.Method.Name)
	}
}
