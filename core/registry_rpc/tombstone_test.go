package registry_rpc

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/towns-protocol/towns/core/contracts/river"
)

// nodeOp adds or removes one stream on a node at a block.
type nodeOp struct {
	block  uint64
	stream int
	remove bool
}

func testStreamID(i int) [32]byte {
	return [32]byte{0xa1, byte(i >> 8), byte(i)}
}

func addsAt(block uint64, from, to int) []nodeOp {
	var ops []nodeOp
	for i := from; i < to; i++ {
		ops = append(ops, nodeOp{block: block, stream: i})
	}
	return ops
}

func removesAt(block uint64, streams ...int) []nodeOp {
	var ops []nodeOp
	for _, i := range streams {
		ops = append(ops, nodeOp{block: block, stream: i, remove: true})
	}
	return ops
}

func joinOps(groups ...[]nodeOp) []nodeOp {
	var ops []nodeOp
	for _, g := range groups {
		ops = append(ops, g...)
	}
	return ops
}

// randomOps yields a random valid history in which removed streams may return.
func randomOps(seed uint64, blocks uint64, streams int) []nodeOp {
	rng := rand.New(rand.NewPCG(seed, seed))
	active := make([]bool, streams)
	var ops []nodeOp
	for block := uint64(1); block <= blocks; block++ {
		for range rng.IntN(4) {
			i := rng.IntN(streams)
			ops = append(ops, nodeOp{block: block, stream: i, remove: active[i]})
			active[i] = !active[i]
		}
	}
	return ops
}

// openTombstoneStore returns a store sealed at head holding stream rows 0..streams-1.
func openTombstoneStore(t *testing.T, head uint64, streams int) (*Store, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	store, _, pool := openTestStore(t)
	require.NoError(t, store.EnsureMeta(ctx, 550, common.Address{1}, common.Address{2}, head, true))
	for i := range streams {
		id := testStreamID(i)
		_, err := pool.Exec(ctx, `INSERT INTO streams VALUES ($1, $2, $2, 0, 1, 0, '{}', $2, NULL, 0, 0)`, i, id[:])
		require.NoError(t, err)
	}
	return store, pool
}

func applyOps(t *testing.T, pool *pgxpool.Pool, node common.Address, ops []nodeOp) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		for _, op := range ops {
			apply := addStreamNodeTx
			if op.remove {
				apply = removeStreamNodeTx
			}
			if err := apply(ctx, tx, node, testStreamID(op.stream), op.block); err != nil {
				return err
			}
		}
		return nil
	}))
}

func requireNodeIdxInvariants(t *testing.T, pool *pgxpool.Pool, node common.Address) {
	t.Helper()
	var bad int
	require.NoError(t, pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM (
			SELECT idx, created_block, removed_block,
			       ROW_NUMBER() OVER (ORDER BY idx) - 1 AS want_idx,
			       LAG(created_block, 1, 0::bigint) OVER (ORDER BY idx) AS prev_created
			FROM stream_nodes WHERE node_address = $1
		) r
		WHERE idx <> want_idx OR created_block < prev_created OR removed_block < created_block
	`, node.Bytes()).Scan(&bad))
	require.Zero(t, bad, "idx must be dense and created_block non-decreasing on %s", node)
}

// requireMatchesNaive compares every (start, stop) slice and the count at each block against
// the plain COUNT and OFFSET/LIMIT queries. It returns the number of slices compared.
func requireMatchesNaive(
	t *testing.T,
	store *Store,
	pool *pgxpool.Pool,
	node common.Address,
	firstBlock, lastBlock uint64,
) int {
	t.Helper()
	const live = `FROM stream_nodes WHERE node_address = $1 AND created_block <= $2
		AND (removed_block IS NULL OR removed_block > $2)`
	requireNodeIdxInvariants(t, pool, node)

	var rowCount uint64
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM stream_nodes WHERE node_address = $1`, node.Bytes()).Scan(&rowCount))

	g, ctx := errgroup.WithContext(context.Background())
	g.SetLimit(4)
	compared := 0
	for block := firstBlock; block <= lastBlock; block++ {
		compared += int((rowCount + 2) * (rowCount + 3) / 2)
		g.Go(func() error {
			var want uint64
			if err := pool.QueryRow(ctx, `SELECT COUNT(*) `+live, node.Bytes(), int64(block)).Scan(&want); err != nil {
				return err
			}
			got, err := store.GetStreamCountOnNode(ctx, node, block, false)
			if err != nil {
				return err
			}
			if got != want {
				return fmt.Errorf("count at block %d: got %d want %d", block, got, want)
			}
			for start := uint64(0); start <= rowCount+1; start++ {
				for stop := start + 1; stop <= rowCount+2; stop++ {
					rows, err := pool.Query(ctx, `SELECT stream_id `+live+` ORDER BY idx OFFSET $3 LIMIT $4`,
						node.Bytes(), int64(block), int64(start), int64(stop-start))
					if err != nil {
						return err
					}
					wantIDs, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
					if err != nil {
						return err
					}
					page, err := store.GetPaginatedStreamsOnNode(ctx, node, start, stop, block, false)
					if err != nil {
						return err
					}
					if len(page) != len(wantIDs) {
						return fmt.Errorf(
							"block %d [%d,%d): got %d rows want %d",
							block,
							start,
							stop,
							len(page),
							len(wantIDs),
						)
					}
					for i := range page {
						if page[i].Id != [32]byte(wantIDs[i]) {
							return fmt.Errorf("block %d [%d,%d): wrong stream at %d", block, start, stop, i)
						}
					}
				}
			}
			return nil
		})
	}
	require.NoError(t, g.Wait())
	return compared
}

func TestNodePagingMatchesNaiveQuery(t *testing.T) {
	const head, streams = 12, 16
	// One database holds every layout under its own node, so reads must also ignore other nodes' tombstones.
	store, pool := openTombstoneStore(t, head, streams)

	layouts := []struct {
		name string
		ops  []nodeOp
	}{
		{"empty node", nil},
		{"no tombstones", joinOps(addsAt(2, 0, 6), addsAt(5, 6, 12))},
		{"one tombstone", joinOps(addsAt(2, 0, 12), removesAt(6, 5))},
		{"scattered", joinOps(addsAt(2, 0, 12), removesAt(4, 1, 7), removesAt(6, 4), removesAt(8, 10))},
		{"run at idx 0", joinOps(addsAt(2, 0, 12), removesAt(6, 0, 1, 2, 3, 4))},
		{"run in the middle", joinOps(addsAt(2, 0, 12), removesAt(6, 3, 4, 5, 6, 7))},
		{"run at the end", joinOps(addsAt(2, 0, 12), removesAt(6, 7, 8, 9, 10, 11))},
		{"two runs removed back to front", joinOps(addsAt(2, 0, 12), removesAt(5, 8, 9, 10), removesAt(7, 2, 1, 0))},
		{"everything removed", joinOps(addsAt(2, 0, 8), removesAt(6, 0, 1, 2, 3, 4, 5, 6, 7))},
		{"added after removals", joinOps(addsAt(2, 0, 6), removesAt(4, 1, 2), addsAt(6, 6, 12), removesAt(8, 0, 7))},
		{
			"re-added later",
			joinOps(addsAt(2, 0, 6), removesAt(4, 2), addsAt(6, 2, 3), removesAt(8, 2), addsAt(10, 2, 3)),
		},
		{"re-added in the same block", joinOps(addsAt(2, 0, 6), removesAt(5, 0, 3), addsAt(5, 0, 1), addsAt(5, 3, 4))},
		{
			"added and removed in one block",
			joinOps(addsAt(2, 0, 4), addsAt(5, 4, 8), removesAt(5, 5, 6), addsAt(7, 8, 10)),
		},
		{"random 1", randomOps(1, head, streams)},
		{"random 2", randomOps(2, head, streams)},
		{"random 3", randomOps(3, head, streams)},
	}
	for i, l := range layouts {
		applyOps(t, pool, common.Address{0x10, byte(i)}, l.ops)
	}
	total := 0
	for i, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			total += requireMatchesNaive(t, store, pool, common.Address{0x10, byte(i)}, 0, head)
		})
	}
	t.Logf("compared %d slices", total)
}

func TestNodePagingAtHistoricalBlocks(t *testing.T) {
	ctx := context.Background()
	store, pool := openTombstoneStore(t, 50, 3)
	node := common.Address{0x20}
	// Stream 0 lives in [10, 20), stream 1 from 12 on, stream 2 in [30, 40).
	applyOps(t, pool, node, []nodeOp{
		{block: 10, stream: 0},
		{block: 12, stream: 1},
		{block: 20, stream: 0, remove: true},
		{block: 30, stream: 2},
		{block: 40, stream: 2, remove: true},
	})
	for _, tc := range []struct {
		block uint64
		want  []int
	}{
		{9, nil},
		{10, []int{0}},
		{15, []int{0, 1}},
		{19, []int{0, 1}},
		{20, []int{1}},
		{25, []int{1}},
		{30, []int{1, 2}},
		{39, []int{1, 2}},
		{40, []int{1}},
		{50, []int{1}},
	} {
		page, err := store.GetPaginatedStreamsOnNode(ctx, node, 0, 10, tc.block, false)
		require.NoError(t, err)
		require.Len(t, page, len(tc.want), "block %d", tc.block)
		for i, s := range tc.want {
			require.Equal(t, testStreamID(s), page[i].Id, "block %d", tc.block)
		}
		count, err := store.GetStreamCountOnNode(ctx, node, tc.block, false)
		require.NoError(t, err)
		require.Equal(t, uint64(len(tc.want)), count, "block %d", tc.block)
	}
	_, err := store.GetPaginatedStreamsOnNode(ctx, node, 0, 10, 51, false)
	require.ErrorContains(t, err, "not sealed")
	_, err = store.GetStreamCountOnNode(ctx, node, 51, false)
	require.ErrorContains(t, err, "not sealed")
}

func TestNodePagingBounds(t *testing.T) {
	ctx := context.Background()
	store, pool := openTombstoneStore(t, 10, 6)
	node := common.Address{0x30}
	applyOps(t, pool, node, joinOps(addsAt(1, 0, 6), removesAt(2, 0, 3)))

	for _, tc := range []struct {
		start, stop uint64
		want        int
	}{
		{0, math.MaxUint64, 4},
		{1, math.MaxInt64, 3},
		{3, math.MaxInt64 + 1, 1},
		{4, 5, 0},
		{4, math.MaxUint64, 0},
		{1 << 62, 1<<62 + 5, 0},
		{math.MaxInt64, math.MaxUint64, 0},
		{math.MaxInt64 + 1, math.MaxUint64, 0},
		{math.MaxUint64 - 1, math.MaxUint64, 0},
		{2, 2, 0},
		{3, 1, 0},
	} {
		page, err := store.GetPaginatedStreamsOnNode(ctx, node, tc.start, tc.stop, 0, true)
		require.NoError(t, err, "[%d,%d)", tc.start, tc.stop)
		require.NotNil(t, page)
		require.Len(t, page, tc.want, "[%d,%d)", tc.start, tc.stop)
	}
}

func TestNodeIdxInvariantsUnderRollbackAndReorder(t *testing.T) {
	ctx := context.Background()
	store, pool := openTombstoneStore(t, 10, 4)
	node := common.Address{0x40}
	applyOps(t, pool, node, addsAt(5, 0, 2))

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }() // covers both; an open transaction would block pool.Close
	require.NoError(t, addStreamNodeTx(ctx, tx, node, testStreamID(2), 6))
	require.NoError(t, removeStreamNodeTx(ctx, tx, node, testStreamID(0), 6))
	require.NoError(t, tx.Rollback(ctx))

	// Appending behind the newest row would break the prefix property, so it must be refused.
	tx, err = pool.Begin(ctx)
	require.NoError(t, err)
	require.ErrorContains(t, addStreamNodeTx(ctx, tx, node, testStreamID(2), 4), "cannot append")
	require.NoError(t, tx.Rollback(ctx))

	applyOps(t, pool, node, addsAt(7, 3, 4))
	requireMatchesNaive(t, store, pool, node, 0, 10)
	count, err := store.GetStreamCountOnNode(ctx, node, 0, true)
	require.NoError(t, err)
	require.Equal(t, uint64(3), count)
}

// TestNodeIdxInvariantsAcrossWriters drives every method that touches stream_nodes through signed
// transactions, then checks an export taken midway that replays the rest and is promoted.
func TestNodeIdxInvariantsAcrossWriters(t *testing.T) {
	ctx := context.Background()
	src, abis, pool := openTestStore(t)
	const chainID = uint64(550)
	regAddr := common.HexToAddress("0x1298c03Fde548dc433a452573E36A713b38A0404")
	ownerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	nodeKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	owner := crypto.PubkeyToAddress(ownerKey.PublicKey)
	n1 := crypto.PubkeyToAddress(nodeKey.PublicKey)
	n2, n3 := common.Address{0x22}, common.Address{0x33}
	require.NoError(t, src.EnsureMeta(ctx, chainID, regAddr, owner, 100, true))

	srv := httptest.NewServer(NewServer(src, abis, nil, nil).InternalHandler(nil))
	defer srv.Close()
	client, err := ethclient.DialContext(ctx, srv.URL)
	require.NoError(t, err)
	defer client.Close()

	asOwner := func(data []byte, err error) {
		t.Helper()
		require.NoError(t, err)
		sendAndSealTx(t, ctx, src, client, chainID, ownerKey, regAddr, data)
	}
	asNode := func(data []byte) {
		t.Helper()
		sendAndSealTx(t, ctx, src, client, chainID, nodeKey, regAddr, data)
	}
	asOwner(abis.OperatorABI.Pack("approveOperator", owner))
	asOwner(abis.ConfigABI.Pack("approveConfigurationManager", owner))
	for i, n := range []common.Address{n1, n2, n3} {
		asOwner(abis.NodeABI.Pack("registerNode", n, fmt.Sprintf("https://n%d.test", i), river.NodeStatus_Operational))
	}

	id := testStreamID
	hash := func(i int) [32]byte { return crypto.Keccak256Hash([]byte{byte(i)}) }
	allocate := func(i int, nodes ...common.Address) {
		t.Helper()
		asNode(river.StreamRegistry.PackAllocateStream(id(i), nodes, hash(i), []byte("g")))
	}
	place := func(method string, i int, n common.Address) {
		t.Helper()
		data, err := abis.StreamABI.Pack(method, id(i), n)
		require.NoError(t, err)
		asNode(data)
	}
	replicate := func(i int, nodes ...common.Address) {
		t.Helper()
		asOwner(river.StreamRegistry.PackSetStreamReplicationFactor([]river.SetStreamReplicationFactor{
			{StreamId: id(i), Nodes: nodes, ReplicationFactor: 1},
		}), nil)
	}
	for i := range 5 {
		allocate(i, n1, n2)
	}
	place("removeStreamFromNode", 1, n1)

	// Export into a second schema so source and replica coexist in one test database.
	const schema = "tombstone_replica"
	_, err = pool.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE; CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DROP SCHEMA `+schema+` CASCADE`) })
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	dstPool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer dstPool.Close()
	dst := NewStore(dstPool, abis)
	exported, err := ExportSnapshot(
		ctx,
		dst,
		abis,
		ExportOptions{RPCURL: srv.URL, RegistryAddr: regAddr, Pinned: true},
		nil,
	)
	require.NoError(t, err)

	place("placeStreamOnNode", 1, n1) // return after removal
	place("removeStreamFromNode", 0, n1)
	place("removeStreamFromNode", 2, n1)
	asNode(river.StreamRegistry.PackSetStreamLastMiniblockBatch([]river.SetMiniblock{
		{StreamId: id(3), PrevMiniBlockHash: hash(3), LastMiniblockHash: hash(30), LastMiniblockNum: 1},
	}))
	replicate(3, n1, n3)     // n1 stays, n2 leaves, n3 joins
	replicate(4, n2, n2, n1) // duplicate node
	allocate(5, n1)
	place("placeStreamOnNode", 0, n1)
	data, err := abis.StreamABI.Pack("addStream", id(6), hash(6), river.Stream{
		LastMiniblockHash: hash(6), LastMiniblockNum: 4, Reserved0: 1, Nodes: []common.Address{n3, n1},
	})
	require.NoError(t, err)
	asNode(data)

	// A revert part-way through a batch must leave no trace.
	revert := river.StreamRegistry.PackSetStreamReplicationFactor([]river.SetStreamReplicationFactor{
		{StreamId: id(5), Nodes: []common.Address{n2}, ReplicationFactor: 1},
		{StreamId: id(99), Nodes: []common.Address{n2}, ReplicationFactor: 1},
	})
	binding := abis.Methods[[4]byte(revert[:4])]
	require.NoError(t, func() error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = src.execWriteMethodTx(ctx, tx, binding, revert[4:], owner, owner, regAddr, 1000, 0)
		require.ErrorContains(t, err, ErrNotFound)
		return nil
	}())
	allocate(7, n1, n2, n3)

	head, err := src.HeadBlock(ctx)
	require.NoError(t, err)
	synced, err := FollowLogs(ctx, dst, abis, srv.URL, regAddr, true, 0, nil)
	require.NoError(t, err)
	require.Equal(t, head.Number, synced)

	for _, n := range []common.Address{n1, n2, n3} {
		requireMatchesNaive(t, src, pool, n, 100, head.Number)
		requireMatchesNaive(t, dst, dstPool, n, exported-1, synced)
		want, err := src.GetStreamCountOnNode(ctx, n, 0, true)
		require.NoError(t, err)
		got, err := dst.GetStreamCountOnNode(ctx, n, 0, true)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}

	// Promotion moves the head forward, so new writes still land above every replayed row.
	promoted, err := dst.PromoteAuthoritative(ctx, 1000)
	require.NoError(t, err)
	dstSrv := httptest.NewServer(NewServer(dst, abis, nil, nil).InternalHandler(nil))
	defer dstSrv.Close()
	dstClient, err := ethclient.DialContext(ctx, dstSrv.URL)
	require.NoError(t, err)
	defer dstClient.Close()
	data, err = abis.StreamABI.Pack("removeStreamFromNode", id(7), n1)
	require.NoError(t, err)
	sendAndSealTx(t, ctx, dst, dstClient, chainID, nodeKey, regAddr, data)
	data, err = abis.StreamABI.Pack("placeStreamOnNode", id(7), n1)
	require.NoError(t, err)
	sendAndSealTx(t, ctx, dst, dstClient, chainID, nodeKey, regAddr, data)
	requireMatchesNaive(t, dst, dstPool, n1, promoted-1, promoted+2)
}
