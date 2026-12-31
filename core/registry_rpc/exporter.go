package registry_rpc

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/towns-protocol/towns/core/blockchain"
	"github.com/towns-protocol/towns/core/contracts/river"
)

type ExportOptions struct {
	RPCURL                string
	RegistryAddr          common.Address
	PageSize              int64
	Workers               int
	MaxStreams            int64 // 0 = all streams (useful for smoke/dry-run tests)
	ConfigManagers        []common.Address
	Pinned                bool // true = pin reads to start block (requires archive node); false = read latest capped at totalStreams + follow from startBlock+1
	Force                 bool // required to overwrite a DB where write_enabled=true
	FetchAllGenesisHashes bool // true = also fetch genesis_miniblock_hash for mb>0 streams (slower); false = only fetch mb==0 genesis miniblocks (mb>0 stores 0x0)
}

// ExportSnapshot exports RiverRegistry state from an existing River Chain RPC into Postgres,
// using COPY for multi-million-stream throughput. Refuses to truncate an authoritative DB
// (write_enabled=true) unless opts.Force is set.
func ExportSnapshot(
	ctx context.Context,
	store *Store,
	abis *ContractABIs,
	opts ExportOptions,
	log *zap.SugaredLogger,
) (uint64, error) {
	if log == nil {
		log = zap.NewNop().Sugar()
	}
	if opts.PageSize <= 0 {
		opts.PageSize = 500
	}
	if opts.Workers <= 0 {
		opts.Workers = 16
	}

	if err := store.InitSchema(ctx); err != nil {
		return 0, err
	}
	if existing, err := store.GetMeta(ctx); err == nil && existing.WriteEnabled && !opts.Force {
		return 0, fmt.Errorf(
			"refusing to export/truncate authoritative database (write_enabled=true); pass --force to override",
		)
	}

	client, err := ethclient.DialContext(ctx, opts.RPCURL)
	if err != nil {
		return 0, fmt.Errorf("dial river rpc: %w", err)
	}
	defer client.Close()

	chainIDBig, err := client.ChainID(ctx)
	if err != nil {
		return 0, fmt.Errorf("eth_chainId: %w", err)
	}
	chainID := chainIDBig.Uint64()

	headNum, err := client.BlockNumber(ctx)
	if err != nil {
		return 0, fmt.Errorf("eth_blockNumber: %w", err)
	}
	var readBlockNum blockchain.BlockNumber
	var callOpts *bind.CallOpts
	var rpcBlockTag string
	if opts.Pinned {
		readBlockNum = blockchain.BlockNumber(headNum)
		callOpts = &bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(headNum)}
		rpcBlockTag = hexutil.EncodeUint64(headNum)
	} else {
		readBlockNum = 0 // latest (safe on non-archive op-geth nodes)
		callOpts = &bind.CallOpts{Context: ctx}
		rpcBlockTag = "latest"
	}

	log.Infow(
		"Starting RiverRegistry snapshot export",
		"chainId",
		chainID,
		"startBlock",
		headNum,
		"pinned",
		opts.Pinned,
		"registry",
		opts.RegistryAddr.Hex(),
	)

	nodeReg, err := river.NewNodeRegistryV1(opts.RegistryAddr, client)
	if err != nil {
		return 0, err
	}
	opReg, err := river.NewOperatorRegistryV1(opts.RegistryAddr, client)
	if err != nil {
		return 0, err
	}
	cfgReg, err := river.NewRiverConfigV1(opts.RegistryAddr, client)
	if err != nil {
		return 0, err
	}
	streamReg := river.StreamRegistry.NewInstance(client, opts.RegistryAddr)

	// 1. Read owner()
	var ownerBlock *big.Int
	if opts.Pinned {
		ownerBlock = new(big.Int).SetUint64(headNum)
	}
	ownerAddr, err := callOwner(ctx, client, abis, opts.RegistryAddr, ownerBlock)
	if err != nil {
		return 0, fmt.Errorf("call owner(): %w", err)
	}

	// 2. Read operators, nodes, config, stream count
	operators, err := opReg.GetAllOperators(callOpts)
	if err != nil {
		return 0, fmt.Errorf("getAllOperators: %w", err)
	}
	nodes, err := nodeReg.GetAllNodes(callOpts)
	if err != nil {
		return 0, fmt.Errorf("getAllNodes: %w", err)
	}
	settings, err := cfgReg.GetAllConfiguration(callOpts)
	if err != nil {
		return 0, fmt.Errorf("getAllConfiguration: %w", err)
	}
	totalStreams, err := streamReg.GetStreamCount(ctx, blockchain.BlockNumber(headNum))
	if err != nil {
		if opts.Pinned {
			return 0, fmt.Errorf("pinned getStreamCount: %w", err)
		}
		// Fall back to latest if the upstream node doesn't retain startBlock state.
		totalStreams, err = streamReg.GetStreamCount(ctx, 0)
		if err != nil {
			return 0, fmt.Errorf("getStreamCount: %w", err)
		}
	}

	// Optional getLastNodeIndex (may revert with Diamond_UnsupportedFunction on older facets).
	var lastNodeIdx uint32
	if idx, lerr := nodeReg.GetLastNodeIndex(callOpts); lerr == nil {
		lastNodeIdx = idx
	}

	// Fetch live nonces for all nodes, operators, owner, and config managers.
	nonceAddrs := map[common.Address]struct{}{ownerAddr: {}}
	for _, n := range nodes {
		nonceAddrs[n.NodeAddress] = struct{}{}
		nonceAddrs[n.Operator] = struct{}{}
	}
	for _, op := range operators {
		nonceAddrs[op] = struct{}{}
	}
	for _, cm := range opts.ConfigManagers {
		nonceAddrs[cm] = struct{}{}
	}
	nonces := make(map[common.Address]uint64, len(nonceAddrs))
	for addr := range nonceAddrs {
		n, err := client.NonceAt(ctx, addr, ownerBlock)
		if err != nil {
			return 0, fmt.Errorf("nonceAt %s: %w", addr.Hex(), err)
		}
		nonces[addr] = n
	}

	// Check which operators/owner are config managers via isConfigurationManager.
	cfgManagers := make([]common.Address, 0, len(opts.ConfigManagers)+2)
	seenCM := map[common.Address]bool{}
	for addr := range nonceAddrs {
		ok, err := cfgReg.IsConfigurationManager(callOpts, addr)
		if err != nil {
			return 0, fmt.Errorf("isConfigurationManager %s: %w", addr.Hex(), err)
		}
		if ok && !seenCM[addr] {
			seenCM[addr] = true
			cfgManagers = append(cfgManagers, addr)
		}
	}

	limitStreams := totalStreams
	if opts.MaxStreams > 0 && opts.MaxStreams < limitStreams {
		limitStreams = opts.MaxStreams
	}
	log.Infow("Fetched registry metadata",
		"owner", ownerAddr.Hex(),
		"operators", len(operators),
		"nodes", len(nodes),
		"settings", len(settings),
		"configManagers", len(cfgManagers),
		"totalStreams", totalStreams,
		"exportLimit", limitStreams,
	)

	// 3. Reset tables & write metadata inside a transaction (re-check write_enabled under lock).
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var lockedWriteEnabled bool
	if err := tx.QueryRow(ctx, `SELECT write_enabled FROM chain_meta WHERE id = 1 FOR UPDATE`).Scan(&lockedWriteEnabled); err == nil &&
		lockedWriteEnabled &&
		!opts.Force {
		return 0, fmt.Errorf(
			"refusing to export/truncate authoritative database (write_enabled=true); pass --force to override",
		)
	}

	if _, err := tx.Exec(ctx, `
		TRUNCATE TABLE stream_nodes, stream_history, streams, nodes, operators, config_managers, config_settings, event_logs, tx_receipts, nonces, blocks, chain_meta
	`); err != nil {
		return 0, err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO chain_meta (id, chain_id, registry_address, owner_address, last_node_index, write_enabled, last_synced_block)
		VALUES (1, $1, $2, $3, $4, FALSE, $5)
	`, int64(chainID), opts.RegistryAddr.Bytes(), ownerAddr.Bytes(), int32(lastNodeIdx), int64(headNum)); err != nil {
		return 0, err
	}

	blockHash := ComputeSyntheticBlockHash(chainID, headNum)
	if _, err := tx.Exec(ctx, `INSERT INTO blocks (block_num, block_hash, created_at) VALUES ($1, $2, now())`, int64(headNum), blockHash.Bytes()); err != nil {
		return 0, err
	}

	for _, op := range operators {
		if _, err := tx.Exec(ctx, `INSERT INTO operators (operator_address) VALUES ($1) ON CONFLICT DO NOTHING`, op.Bytes()); err != nil {
			return 0, err
		}
	}
	for _, n := range nodes {
		if _, err := tx.Exec(ctx, `
			INSERT INTO nodes (node_address, operator, url, status, permanent_index, comet_bft_pub_key)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, n.NodeAddress.Bytes(), n.Operator.Bytes(), n.Url, int16(n.Status), int32(n.PermanentIndex), n.CometBftPubKey[:]); err != nil {
			return 0, err
		}
	}
	for _, cm := range cfgManagers {
		if _, err := tx.Exec(ctx, `INSERT INTO config_managers (manager_address) VALUES ($1) ON CONFLICT DO NOTHING`, cm.Bytes()); err != nil {
			return 0, err
		}
	}
	for _, st := range settings {
		if _, err := tx.Exec(ctx, `
			INSERT INTO config_settings (key, block_number, value) VALUES ($1, $2, $3)
			ON CONFLICT (key, block_number) DO UPDATE SET value = EXCLUDED.value
		`, st.Key[:], int64(st.BlockNumber), st.Value); err != nil {
			return 0, err
		}
	}
	for addr, nonce := range nonces {
		if _, err := tx.Exec(ctx, `
			INSERT INTO nonces (address, nonce) VALUES ($1, $2)
			ON CONFLICT (address) DO UPDATE SET nonce = EXCLUDED.nonce
		`, addr.Bytes(), int64(nonce)); err != nil {
			return 0, err
		}
	}
	// Keep the reset and all writes in one transaction. A failed or
	// interrupted COPY must leave the previous snapshot intact.
	// 4. Parallel paginated export of all streams using COPY FROM into Postgres.
	type pageResult struct {
		start   int64
		streams []river.StreamWithId
	}
	pageJobs := make(chan int64, opts.Workers*2)
	results := make(chan pageResult, opts.Workers*2)
	errCh := make(chan error, 1)

	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()

	var wg sync.WaitGroup
	for w := 0; w < opts.Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for start := range pageJobs {
				stop := min(start+opts.PageSize, limitStreams)
				var page []river.StreamWithId
				var perr error
				for attempt := 0; attempt < 6; attempt++ {
					callCtx, ccancel := context.WithTimeout(fetchCtx, 30*time.Second)
					page, _, perr = streamReg.GetPaginatedStreams(callCtx, readBlockNum, start, stop)
					ccancel()
					if perr == nil {
						break
					}
					select {
					case <-fetchCtx.Done():
						return
					case <-time.After(time.Duration(attempt+1) * 500 * time.Millisecond):
					}
				}
				if perr != nil {
					select {
					case errCh <- fmt.Errorf("getPaginatedStreams(%d,%d): %w", start, stop, perr):
					default:
					}
					cancelFetch()
					return
				}
				select {
				case results <- pageResult{start: start, streams: page}:
				case <-fetchCtx.Done():
					return
				}
			}
		}()
	}

	go func() {
		defer close(pageJobs)
		for start := int64(0); start < limitStreams; start += opts.PageSize {
			select {
			case pageJobs <- start:
			case <-fetchCtx.Done():
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		close(results)
	}()

	startTime := time.Now()
	var copied atomic.Int64
	var genesisFetchIDs [][32]byte
	var zeroHash [32]byte
	lastLog := time.Now()

	for pr := range results {
		if int64(len(pr.streams)) != min(opts.PageSize, limitStreams-pr.start) {
			return 0, fmt.Errorf("incomplete streams page at %d: received %d", pr.start, len(pr.streams))
		}
		rows := make([][]any, 0, len(pr.streams))
		for i, st := range pr.streams {
			idx := pr.start + int64(i)
			if st.Id != ([32]byte{}) && (st.Stream.LastMiniblockNum == 0 || opts.FetchAllGenesisHashes) {
				genesisFetchIDs = append(genesisFetchIDs, st.Id)
			}
			rows = append(rows, []any{
				idx,
				st.Id[:],
				st.Stream.LastMiniblockHash[:],
				int64(st.Stream.LastMiniblockNum),
				int64(st.Stream.Reserved0),
				int64(st.Stream.Flags),
				encodeAddresses(st.Stream.Nodes),
				zeroHash[:], // populated for mb==0 (or all streams if FetchAllGenesisHashes) below
				[]byte(nil),
				int64(headNum),
				int64(headNum),
			})
		}
		if len(rows) > 0 {
			_, cerr := tx.CopyFrom(
				ctx,
				pgx.Identifier{"streams"},
				[]string{
					"idx", "stream_id", "last_miniblock_hash", "last_miniblock_num",
					"reserved0", "flags", "nodes", "genesis_miniblock_hash",
					"genesis_miniblock", "created_block", "updated_block",
				},
				pgx.CopyFromRows(rows),
			)
			if cerr != nil {
				cancelFetch()
				return 0, fmt.Errorf("copy streams page %d: %w", pr.start, cerr)
			}
			n := copied.Add(int64(len(rows)))
			if time.Since(lastLog) >= 5*time.Second {
				elapsed := time.Since(startTime).Seconds()
				log.Infow("Export progress",
					"copied", n,
					"target", limitStreams,
					"pct", fmt.Sprintf("%.1f%%", float64(n)*100/float64(max(limitStreams, 1))),
					"streamsPerSec", int(float64(n)/max(elapsed, 0.001)),
				)
				lastLog = time.Now()
			}
		}
	}

	select {
	case err := <-errCh:
		return 0, err
	default:
	}

	// 5. Fetch genesis miniblock hash & bytes for mb == 0 streams (or all streams when FetchAllGenesisHashes=true)
	// using JSON-RPC batching (100/batch).
	if len(genesisFetchIDs) > 0 {
		log.Infow(
			"Fetching genesis miniblocks (batched)",
			"count",
			len(genesisFetchIDs),
			"fetchAllGenesisHashes",
			opts.FetchAllGenesisHashes,
		)
		const genBatchSize = 100
		regHex := opts.RegistryAddr.Hex()

		type genBatchJob struct {
			ids [][32]byte
		}
		gJobs := make(chan genBatchJob, opts.Workers*2)
		var gwg sync.WaitGroup
		var gErr atomic.Value
		var gDone atomic.Int64
		var batchMu sync.Mutex // pgx transactions share a single connection
		gStart := time.Now()

		rpcCli := client.Client()
		for w := 0; w < opts.Workers; w++ {
			gwg.Add(1)
			go func() {
				defer gwg.Done()
				for job := range gJobs {
					if gErr.Load() != nil {
						continue
					}
					elems := make([]rpc.BatchElem, len(job.ids))
					resHex := make([]string, len(job.ids))
					for i, sid := range job.ids {
						calldata := river.StreamRegistry.PackGetStreamWithGenesis(sid)
						elems[i] = rpc.BatchElem{
							Method: "eth_call",
							Args: []any{
								map[string]any{"to": regHex, "data": hexutil.Encode(calldata)},
								rpcBlockTag,
							},
							Result: &resHex[i],
						}
					}

					var berr error
					for attempt := 0; attempt < 5; attempt++ {
						bctx, bcancel := context.WithTimeout(ctx, 30*time.Second)
						berr = rpcCli.BatchCallContext(bctx, elems)
						bcancel()
						if berr == nil {
							break
						}
						time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
					}
					if berr != nil {
						gErr.CompareAndSwap(nil, fmt.Errorf("batch getStreamWithGenesis: %w", berr))
						continue
					}

					pgBatch := &pgx.Batch{}
					for i, sid := range job.ids {
						if elems[i].Error != nil {
							gErr.CompareAndSwap(nil, fmt.Errorf("getStreamWithGenesis %x: %w", sid, elems[i].Error))
							continue
						}
						rawOut, derr := hexutil.Decode(resHex[i])
						if derr != nil {
							gErr.CompareAndSwap(nil, fmt.Errorf("decode hex %x: %w", sid, derr))
							continue
						}
						unpacked, uerr := river.StreamRegistry.UnpackGetStreamWithGenesis(rawOut)
						if uerr != nil {
							gErr.CompareAndSwap(nil, fmt.Errorf("unpack getStreamWithGenesis %x: %w", sid, uerr))
							continue
						}
						pgBatch.Queue(
							`UPDATE streams SET genesis_miniblock_hash = $1, genesis_miniblock = $2 WHERE stream_id = $3`,
							unpacked.Arg1[:],
							unpacked.Arg2,
							sid[:],
						)
					}
					batchMu.Lock()
					br := tx.SendBatch(ctx, pgBatch)
					for i := 0; i < pgBatch.Len(); i++ {
						if _, eerr := br.Exec(); eerr != nil {
							gErr.CompareAndSwap(nil, eerr)
							break
						}
					}
					if closeErr := br.Close(); closeErr != nil {
						gErr.CompareAndSwap(nil, closeErr)
					}
					batchMu.Unlock()

					done := gDone.Add(int64(len(job.ids)))
					if done%10000 < int64(len(job.ids)) {
						log.Infow("Genesis fetch progress",
							"done", done,
							"total", len(genesisFetchIDs),
							"perSec", int(float64(done)/max(time.Since(gStart).Seconds(), 0.001)),
						)
					}
				}
			}()
		}

		for i := 0; i < len(genesisFetchIDs); i += genBatchSize {
			end := min(i+genBatchSize, len(genesisFetchIDs))
			gJobs <- genBatchJob{ids: genesisFetchIDs[i:end]}
		}
		close(gJobs)
		gwg.Wait()
		if v := gErr.Load(); v != nil {
			return 0, v.(error)
		}
	}

	// 6. Build dense per-node reverse index stream_nodes in SQL.
	log.Infow("Building dense stream_nodes reverse index")
	if _, err := tx.Exec(ctx, `
		INSERT INTO stream_nodes (node_address, idx, stream_id, created_block, removed_block)
		SELECT
			node_addr,
			(ROW_NUMBER() OVER (PARTITION BY node_addr ORDER BY s.idx) - 1) AS idx,
			s.stream_id,
			s.created_block,
			NULL
		FROM streams s
		-- Preserve ordered streams.nodes, but rank each membership only once.
		CROSS JOIN LATERAL (
			SELECT DISTINCT addr FROM unnest(s.nodes) AS u(addr)
		) AS membership(node_addr)
	`); err != nil {
		return 0, fmt.Errorf("build stream_nodes: %w", err)
	}

	if copied.Load() != limitStreams {
		return 0, fmt.Errorf("exported %d of %d streams", copied.Load(), limitStreams)
	}
	if limitStreams == totalStreams {
		if _, err := tx.Exec(ctx, `UPDATE chain_meta SET export_completed=TRUE WHERE id=1`); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	log.Infow("Snapshot export completed",
		"block", headNum,
		"streamsCopied", copied.Load(),
		"genesisFetched", len(genesisFetchIDs),
		"elapsed", time.Since(startTime).Round(time.Millisecond),
	)
	return headNum, nil
}

// FollowLogs incrementally applies RiverRegistry logs from last_synced_block+1 up to head minus confirmations (once or continuously).
func FollowLogs(
	ctx context.Context,
	store *Store,
	abis *ContractABIs,
	rpcURL string,
	registryAddr common.Address,
	once bool,
	confirmations uint64,
	log *zap.SugaredLogger,
) (uint64, error) {
	if log == nil {
		log = zap.NewNop().Sugar()
	}
	client, err := ethclient.DialContext(ctx, rpcURL)
	if err != nil {
		return 0, err
	}
	defer client.Close()

	streamReg := river.StreamRegistry.NewInstance(client, registryAddr)
	nodeReg, err := river.NewNodeRegistryV1(registryAddr, client)
	if err != nil {
		return 0, err
	}
	cfgReg, err := river.NewRiverConfigV1(registryAddr, client)
	if err != nil {
		return 0, err
	}

	const maxBlockChunk = uint64(2000)

	for {
		meta, err := store.GetMeta(ctx)
		if err != nil {
			return 0, err
		}
		if meta.WriteEnabled {
			return meta.LastSyncedBlock, fmt.Errorf("refusing to follow upstream chain while write_enabled=true")
		}
		head, err := client.BlockNumber(ctx)
		if err != nil {
			return 0, err
		}

		head -= min(head, confirmations)
		from := meta.LastSyncedBlock + 1
		if from > head {
			if once {
				if err := refreshNonces(ctx, store, client, meta.OwnerAddress); err != nil {
					return meta.LastSyncedBlock, err
				}
				return meta.LastSyncedBlock, nil
			}
			select {
			case <-ctx.Done():
				return meta.LastSyncedBlock, ctx.Err()
			case <-time.After(2 * time.Second):
				continue
			}
		}

		to := min(from+maxBlockChunk-1, head)
		logs, err := client.FilterLogs(ctx, ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(from),
			ToBlock:   new(big.Int).SetUint64(to),
			Addresses: []common.Address{registryAddr},
		})
		if err != nil {
			return 0, fmt.Errorf("filterLogs %d..%d: %w", from, to, err)
		}

		tx, err := store.pool.Begin(ctx)
		if err != nil {
			return 0, err
		}
		// Lock chain_meta first (canonical lock order) and guard against concurrent promotion (R22).
		var txWriteEnabled bool
		var cursor uint64
		if err := tx.QueryRow(ctx, `SELECT write_enabled, last_synced_block FROM chain_meta WHERE id = 1 FOR UPDATE`).Scan(&txWriteEnabled, &cursor); err != nil {
			_ = tx.Rollback(ctx)
			return 0, err
		}
		if cursor != meta.LastSyncedBlock {
			_ = tx.Rollback(ctx)
			return 0, errors.New("upstream cursor changed during follow")
		}
		if txWriteEnabled {
			_ = tx.Rollback(ctx)
			return meta.LastSyncedBlock, fmt.Errorf("refusing to follow upstream chain while write_enabled=true")
		}
		for i := range logs {
			l := &logs[i]
			if len(l.Topics) == 0 {
				continue
			}
			if err := applyUpstreamLogTx(ctx, tx, abis, streamReg, nodeReg, cfgReg, l); err != nil {
				_ = tx.Rollback(ctx)
				return 0, fmt.Errorf("apply log block=%d index=%d: %w", l.BlockNumber, l.Index, err)
			}
		}

		h := ComputeSyntheticBlockHash(meta.ChainID, to)
		if _, err := tx.Exec(ctx, `
			INSERT INTO blocks (block_num, block_hash, created_at) VALUES ($1, $2, now())
			ON CONFLICT (block_num) DO NOTHING
		`, int64(to), h.Bytes()); err != nil {
			_ = tx.Rollback(ctx)
			return 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE chain_meta SET last_synced_block = $1 WHERE id = 1`, int64(to)); err != nil {
			_ = tx.Rollback(ctx)
			return 0, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}

		log.Infow("Synced upstream blocks", "from", from, "to", to, "head", head, "logsApplied", len(logs))
		if once && to == head {
			if err := refreshNonces(ctx, store, client, meta.OwnerAddress); err != nil {
				return to, err
			}
			return to, nil
		}
	}
}

func refreshNonces(ctx context.Context, store *Store, client *ethclient.Client, ownerAddr common.Address) error {
	addrs := map[common.Address]struct{}{ownerAddr: {}}
	nodes, err := store.GetAllNodes(ctx)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		addrs[n.NodeAddress] = struct{}{}
		addrs[n.Operator] = struct{}{}
	}
	ops, err := store.GetAllOperators(ctx)
	if err != nil {
		return err
	}
	for _, op := range ops {
		addrs[op] = struct{}{}
	}
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var enabled bool
	if err := tx.QueryRow(ctx, `SELECT write_enabled FROM chain_meta WHERE id=1 FOR UPDATE`).Scan(&enabled); err != nil {
		return err
	}
	if enabled {
		return errors.New("cannot refresh nonces after promotion")
	}
	for addr := range addrs {
		n, err := client.NonceAt(ctx, addr, nil)
		if err != nil {
			return fmt.Errorf("refresh nonce %s: %w", addr.Hex(), err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO nonces (address, nonce) VALUES ($1, $2)
			ON CONFLICT (address) DO UPDATE SET nonce = EXCLUDED.nonce
		`, addr.Bytes(), int64(n)); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func applyUpstreamLogTx(
	ctx context.Context,
	tx pgx.Tx,
	abis *ContractABIs,
	streamReg *river.StreamRegistryInstance,
	nodeReg *river.NodeRegistryV1,
	cfgReg *river.RiverConfigV1,
	l *types.Log,
) error {
	switch l.Topics[0] {
	case abis.TopicStreamUpdated:
		parsed, err := river.StreamRegistry.UnpackStreamUpdatedEvent(l)
		if err != nil {
			return err
		}
		events, err := river.ParseStreamUpdatedEvent(parsed)
		if err != nil {
			return err
		}
		for _, ev := range events {
			switch ev.Reason() {
			case river.StreamUpdatedEventTypeAllocate, river.StreamUpdatedEventTypeCreate:
				ss := ev.(*river.StreamState)
				sid := ss.Stream.Id
				st := ss.Stream.Stream

				// Check existence BEFORE making any upstream RPC call (R17).
				var exists bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM streams WHERE stream_id = $1)`, sid[:]).Scan(&exists); err != nil {
					return err
				}
				if exists {
					continue
				}

				// Fetch true genesis_miniblock_hash (and genesis bytes when mb==0) from upstream.
				// Try historical block first; fall back to latest if upstream is a non-archive node (R17).
				var genHash [32]byte
				var genMB []byte
				_, gh, gmb, gerr := streamReg.GetStreamWithGenesis(ctx, sid, blockchain.BlockNumber(l.BlockNumber))
				if gerr != nil {
					latestSt, lgh, lgmb, lerr := streamReg.GetStreamWithGenesis(ctx, sid, 0)
					if lerr != nil {
						return fmt.Errorf(
							"getStreamWithGenesis %x (block=%d err=%v, latest err=%w)",
							sid,
							l.BlockNumber,
							gerr,
							lerr,
						)
					}
					genHash = lgh
					if st.LastMiniblockNum == 0 && latestSt.LastMiniblockNum == 0 {
						genMB = lgmb
					}
					// If latest already advanced past mb 0, leaving genMB=nil is safe because
					// the subsequent LastMiniblockBatchUpdated log clears genesis bytes anyway.
				} else {
					genHash = gh
					if st.LastMiniblockNum == 0 {
						genMB = gmb
					}
				}

				var nextIdx int64
				if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(idx) + 1, 0) FROM streams`).Scan(&nextIdx); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO streams (idx, stream_id, last_miniblock_hash, last_miniblock_num, reserved0, flags, nodes, genesis_miniblock_hash, genesis_miniblock, created_block, updated_block)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10)
				`, nextIdx, sid[:], st.LastMiniblockHash[:], int64(st.LastMiniblockNum), int64(st.Reserved0), int64(st.Flags), encodeAddresses(st.Nodes), genHash[:], genMB, int64(l.BlockNumber)); err != nil {
					return err
				}
				for _, n := range st.Nodes {
					if err := addStreamNodeTx(ctx, tx, n, sid, l.BlockNumber); err != nil {
						return err
					}
				}

			case river.StreamUpdatedEventTypePlacementUpdated:
				ss := ev.(*river.StreamState)
				sid := ss.Stream.Id
				st := ss.Stream.Stream
				var oldNodesBytes [][]byte
				var oldRes0 int64
				if err := tx.QueryRow(ctx, `SELECT nodes, reserved0 FROM streams WHERE stream_id = $1 FOR UPDATE`, sid[:]).Scan(&oldNodesBytes, &oldRes0); err != nil {
					return err
				}
				oldNodes := decodeAddresses(oldNodesBytes)
				if slices.Equal(oldNodes, st.Nodes) && uint64(oldRes0) == st.Reserved0 {
					continue
				}
				for _, oldN := range oldNodes {
					if err := removeStreamNodeTx(ctx, tx, oldN, sid, l.BlockNumber); err != nil {
						return err
					}
				}
				for _, newN := range st.Nodes {
					if err := addStreamNodeTx(ctx, tx, newN, sid, l.BlockNumber); err != nil {
						return err
					}
				}
				if _, err := tx.Exec(ctx, `
					UPDATE streams SET nodes = $1, reserved0 = $2, updated_block = $3 WHERE stream_id = $4
				`, encodeAddresses(st.Nodes), int64(st.Reserved0), int64(l.BlockNumber), sid[:]); err != nil {
					return err
				}

			case river.StreamUpdatedEventTypeLastMiniblockBatchUpdated:
				upd := ev.(*river.StreamMiniblockUpdate)
				var flagsUpdate string
				if upd.IsSealed {
					flagsUpdate = "flags = flags | 1,"
				}
				// Monotonic guard (last_miniblock_num < $2) keeps replay idempotent over unpinned exports.
				q := fmt.Sprintf(`
					UPDATE streams
					SET last_miniblock_hash = $1,
					    last_miniblock_num = $2,
					    %s
					    genesis_miniblock = CASE WHEN last_miniblock_num = 0 AND $2 > 0 THEN NULL ELSE genesis_miniblock END,
					    updated_block = $3
					WHERE stream_id = $4 AND last_miniblock_num < $2
				`, flagsUpdate)
				if _, err := tx.Exec(ctx, q, upd.LastMiniblockHash[:], int64(upd.LastMiniblockNum), int64(l.BlockNumber), upd.StreamId[:]); err != nil {
					return err
				}
			}
		}

	case abis.TopicNodeAdded,
		abis.TopicNodeStatusUpdated,
		abis.TopicNodeUrlUpdated,
		abis.TopicNodeCometBftPubKeyUpdated:
		if len(l.Topics) < 2 {
			return nil
		}
		nodeAddr := common.BytesToAddress(l.Topics[1].Bytes())
		n, err := nodeReg.GetNode(
			&bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(l.BlockNumber)},
			nodeAddr,
		)
		if err != nil {
			// Fall back to latest on non-archive op-geth nodes (R17).
			n, err = nodeReg.GetNode(&bind.CallOpts{Context: ctx}, nodeAddr)
			if err != nil {
				// If the node was subsequently removed before latest, skip the stale upsert (R24);
				// the later NodeRemoved log ensures deletion.
				if strings.Contains(strings.ToUpper(err.Error()), ErrNodeNotFound) {
					return nil
				}
				return err
			}
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO nodes (node_address, operator, url, status, permanent_index, comet_bft_pub_key)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (node_address) DO UPDATE
			SET operator = EXCLUDED.operator, url = EXCLUDED.url, status = EXCLUDED.status,
			    permanent_index = EXCLUDED.permanent_index, comet_bft_pub_key = EXCLUDED.comet_bft_pub_key
		`, n.NodeAddress.Bytes(), n.Operator.Bytes(), n.Url, int16(n.Status), int32(n.PermanentIndex), n.CometBftPubKey[:])
		return err

	case abis.TopicNodeRemoved:
		if len(l.Topics) < 2 {
			return nil
		}
		nodeAddr := common.BytesToAddress(l.Topics[1].Bytes())
		_, err := tx.Exec(ctx, `DELETE FROM nodes WHERE node_address = $1`, nodeAddr.Bytes())
		return err

	case abis.TopicOperatorAdded:
		if len(l.Topics) < 2 {
			return nil
		}
		op := common.BytesToAddress(l.Topics[1].Bytes())
		_, err := tx.Exec(
			ctx,
			`INSERT INTO operators (operator_address) VALUES ($1) ON CONFLICT DO NOTHING`,
			op.Bytes(),
		)
		return err

	case abis.TopicOperatorRemoved:
		if len(l.Topics) < 2 {
			return nil
		}
		op := common.BytesToAddress(l.Topics[1].Bytes())
		_, err := tx.Exec(ctx, `DELETE FROM operators WHERE operator_address = $1`, op.Bytes())
		return err

	case abis.TopicConfigurationManagerAdded:
		if len(l.Topics) < 2 {
			return nil
		}
		mgr := common.BytesToAddress(l.Topics[1].Bytes())
		_, err := tx.Exec(
			ctx,
			`INSERT INTO config_managers (manager_address) VALUES ($1) ON CONFLICT DO NOTHING`,
			mgr.Bytes(),
		)
		return err

	case abis.TopicConfigurationManagerRemoved:
		if len(l.Topics) < 2 {
			return nil
		}
		mgr := common.BytesToAddress(l.Topics[1].Bytes())
		_, err := tx.Exec(ctx, `DELETE FROM config_managers WHERE manager_address = $1`, mgr.Bytes())
		return err

	case abis.TopicConfigurationChanged:
		ev, err := cfgReg.ParseConfigurationChanged(*l)
		if err != nil {
			return err
		}
		if ev.Deleted {
			if ev.Block == ^uint64(0) {
				_, err = tx.Exec(ctx, `DELETE FROM config_settings WHERE key = $1`, ev.Key[:])
			} else {
				_, err = tx.Exec(ctx, `DELETE FROM config_settings WHERE key = $1 AND block_number = $2`, ev.Key[:], int64(ev.Block))
			}
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO config_settings (key, block_number, value) VALUES ($1, $2, $3)
			ON CONFLICT (key, block_number) DO UPDATE SET value = EXCLUDED.value
		`, ev.Key[:], int64(ev.Block), ev.Value)
		return err
	}
	return nil
}

func callOwner(
	ctx context.Context,
	client *ethclient.Client,
	abis *ContractABIs,
	registryAddr common.Address,
	blockNum *big.Int,
) (common.Address, error) {
	data, err := abis.OwnableABI.Pack("owner")
	if err != nil {
		return common.Address{}, err
	}
	raw, err := client.CallContract(ctx, ethereum.CallMsg{To: &registryAddr, Data: data}, blockNum)
	if err != nil {
		return common.Address{}, err
	}
	vals, err := abis.OwnableABI.Unpack("owner", raw)
	if err != nil {
		return common.Address{}, err
	}
	return vals[0].(common.Address), nil
}

type VerifyOptions struct {
	RPCURL       string
	RegistryAddr common.Address
	SampleSize   int
	Pinned       bool // true = query upstream at LastSyncedBlock (requires archive node); false = query upstream at latest
}

// VerifyParity compares live chain 550 state against the Postgres store across all node fields,
// config values, per-node stream counts, random stream samples (including exact node lists and
// genesis data), and raw eth_call ABI byte-level diffs for public allowlisted selectors.
func VerifyParity(
	ctx context.Context,
	store *Store,
	abis *ContractABIs,
	opts VerifyOptions,
	log *zap.SugaredLogger,
) error {
	if log == nil {
		log = zap.NewNop().Sugar()
	}
	client, err := ethclient.DialContext(ctx, opts.RPCURL)
	if err != nil {
		return err
	}
	defer client.Close()

	meta, err := store.GetMeta(ctx)
	if err != nil {
		return err
	}
	checkBlock := meta.LastSyncedBlock
	var bn blockchain.BlockNumber
	var callOpts *bind.CallOpts
	var rawBlockNum *big.Int
	if opts.Pinned {
		bn = blockchain.BlockNumber(checkBlock)
		rawBlockNum = new(big.Int).SetUint64(checkBlock)
		callOpts = &bind.CallOpts{Context: ctx, BlockNumber: rawBlockNum}
	} else {
		bn = 0 // latest
		callOpts = &bind.CallOpts{Context: ctx}
	}

	streamReg := river.StreamRegistry.NewInstance(client, opts.RegistryAddr)
	nodeReg, err := river.NewNodeRegistryV1(opts.RegistryAddr, client)
	if err != nil {
		return err
	}
	cfgReg, err := river.NewRiverConfigV1(opts.RegistryAddr, client)
	if err != nil {
		return err
	}

	// 1. Nodes: compare every field of every node.
	chainNodes, err := nodeReg.GetAllNodes(callOpts)
	if err != nil {
		return err
	}
	dbNodes, err := store.GetAllNodes(ctx)
	if err != nil {
		return err
	}
	if len(chainNodes) != len(dbNodes) {
		return fmt.Errorf("node count mismatch: chain=%d db=%d", len(chainNodes), len(dbNodes))
	}
	dbNodeByAddr := make(map[common.Address]river.Node, len(dbNodes))
	for _, dn := range dbNodes {
		dbNodeByAddr[dn.NodeAddress] = dn
	}
	for _, cn := range chainNodes {
		dn, ok := dbNodeByAddr[cn.NodeAddress]
		if !ok {
			return fmt.Errorf("node %s present on chain but missing in DB", cn.NodeAddress.Hex())
		}
		if cn.Url != dn.Url || cn.Status != dn.Status || cn.Operator != dn.Operator ||
			cn.PermanentIndex != dn.PermanentIndex ||
			cn.CometBftPubKey != dn.CometBftPubKey {
			return fmt.Errorf("node %s field mismatch: chain=%+v db=%+v", cn.NodeAddress.Hex(), cn, dn)
		}
	}

	// 2. Configuration: compare every (key, blockNumber, value) entry.
	chainCfg, err := cfgReg.GetAllConfiguration(callOpts)
	if err != nil {
		return err
	}
	dbCfg, err := store.GetAllConfiguration(ctx)
	if err != nil {
		return err
	}
	if len(chainCfg) != len(dbCfg) {
		return fmt.Errorf("config count mismatch: chain=%d db=%d", len(chainCfg), len(dbCfg))
	}
	type cfgKey struct {
		key   [32]byte
		block uint64
	}
	dbCfgMap := make(map[cfgKey][]byte, len(dbCfg))
	for _, dc := range dbCfg {
		dbCfgMap[cfgKey{key: dc.Key, block: dc.BlockNumber}] = dc.Value
	}
	for _, cc := range chainCfg {
		dv, ok := dbCfgMap[cfgKey{key: cc.Key, block: cc.BlockNumber}]
		if !ok {
			return fmt.Errorf("config key=%x block=%d present on chain but missing in DB", cc.Key, cc.BlockNumber)
		}
		if !bytes.Equal(cc.Value, dv) {
			return fmt.Errorf(
				"config key=%x block=%d value mismatch: chain=%x db=%x",
				cc.Key,
				cc.BlockNumber,
				cc.Value,
				dv,
			)
		}
	}

	// 3. Stream counts and dense index invariant.
	chainTotal, err := streamReg.GetStreamCount(ctx, bn)
	if err != nil {
		return err
	}
	dbTotal, err := store.GetStreamCount(ctx, 0, true)
	if err != nil {
		return err
	}
	if uint64(chainTotal) != dbTotal {
		return fmt.Errorf(
			"stream count mismatch (pinned=%v block=%d): chain=%d db=%d",
			opts.Pinned,
			checkBlock,
			chainTotal,
			dbTotal,
		)
	}

	var actualRows int64
	if err := store.pool.QueryRow(ctx, `SELECT COUNT(*) FROM streams`).Scan(&actualRows); err != nil {
		return err
	}
	if uint64(actualRows) != dbTotal {
		return fmt.Errorf("streams index gap detected: COUNT(*)=%d MAX(idx)+1=%d", actualRows, dbTotal)
	}

	for _, n := range chainNodes {
		cc, err := streamReg.GetStreamCountOnNode(ctx, bn, n.NodeAddress)
		if err != nil {
			return err
		}
		dc, err := store.GetStreamCountOnNode(ctx, n.NodeAddress, 0, true)
		if err != nil {
			return err
		}
		if uint64(cc) != dc {
			return fmt.Errorf(
				"node %s stream count mismatch (note: on-chain set can drift if syncNodesOnStreams was needed): chain=%d db=%d",
				n.NodeAddress.Hex(),
				cc,
				dc,
			)
		}
		var nodeRowCount, nodeMaxPlusOne int64
		if err := store.pool.QueryRow(ctx, `
			SELECT COUNT(*), COALESCE(MAX(idx) + 1, 0) FROM stream_nodes WHERE node_address = $1
		`, n.NodeAddress.Bytes()).Scan(&nodeRowCount, &nodeMaxPlusOne); err != nil {
			return err
		}
		if nodeRowCount != nodeMaxPlusOne {
			return fmt.Errorf(
				"stream_nodes index gap on node %s: COUNT(*)=%d MAX(idx)+1=%d",
				n.NodeAddress.Hex(),
				nodeRowCount,
				nodeMaxPlusOne,
			)
		}
	}

	// 4. Random stream sample: exact fields, ordered node addresses, and genesis parity.
	var firstSampledID [32]byte
	var hasSampled bool
	if opts.SampleSize > 0 && dbTotal > 0 {
		for i := 0; i < opts.SampleSize; i++ {
			idx := rand.Uint64N(dbTotal)
			list, _, err := store.GetPaginatedStreams(ctx, idx, idx+1, 0, true)
			if err != nil || len(list) != 1 {
				return fmt.Errorf("sample idx=%d db read failed: %v", idx, err)
			}
			dbSt := list[0]
			if dbSt.Id == ([32]byte{}) {
				continue
			}
			if !hasSampled {
				firstSampledID = dbSt.Id
				hasSampled = true
			}
			chainSt, chainGenHash, chainGenBytes, err := streamReg.GetStreamWithGenesis(ctx, dbSt.Id, bn)
			if err != nil {
				return fmt.Errorf("sample stream %x chain read failed: %w", dbSt.Id, err)
			}
			if chainSt.LastMiniblockNum != dbSt.Stream.LastMiniblockNum ||
				chainSt.LastMiniblockHash != dbSt.Stream.LastMiniblockHash ||
				chainSt.Flags != dbSt.Stream.Flags ||
				chainSt.Reserved0 != dbSt.Stream.Reserved0 ||
				!slices.Equal(chainSt.Nodes, dbSt.Stream.Nodes) {
				return fmt.Errorf("sample stream %x mismatch: chain=%+v db=%+v", dbSt.Id, chainSt, dbSt.Stream)
			}
			_, dbGenHash, dbGenBytes, err := store.GetStreamWithGenesis(ctx, dbSt.Id, 0, true)
			if err != nil {
				return fmt.Errorf("sample stream %x db genesis read failed: %w", dbSt.Id, err)
			}
			if dbSt.Stream.LastMiniblockNum == 0 {
				if chainGenHash != dbGenHash || !bytes.Equal(chainGenBytes, dbGenBytes) {
					return fmt.Errorf(
						"sample mb==0 stream %x genesis mismatch: chainHash=%x dbHash=%x chainLen=%d dbLen=%d",
						dbSt.Id,
						chainGenHash,
						dbGenHash,
						len(chainGenBytes),
						len(dbGenBytes),
					)
				}
			} else if dbGenHash != ([32]byte{}) && chainGenHash != dbGenHash {
				return fmt.Errorf("sample stream %x genesis hash mismatch: chainHash=%x dbHash=%x", dbSt.Id, chainGenHash, dbGenHash)
			}
		}
	}

	// 5. Raw eth_call ABI byte-diff against local public Server for allowlisted functions + NOT_FOUND revert.
	if abis != nil {
		localSrv := NewServer(store, abis, log, nil)
		localSrv.SetCacheTTL(0)

		compareEthCall := func(label string, calldata []byte, expectNotFound bool) error {
			upstreamOut, upstreamErr := client.CallContract(ctx, ethereum.CallMsg{
				To:   &opts.RegistryAddr,
				Data: calldata,
			}, rawBlockNum)

			rawParams, _ := json.Marshal([]any{
				map[string]any{"to": opts.RegistryAddr.Hex(), "data": hexutil.Encode(calldata)},
				"latest",
			})
			localRes, localErr := localSrv.handleMethod(ctx, "eth_call", rawParams, true)

			if expectNotFound {
				if upstreamErr == nil {
					return fmt.Errorf(
						"raw eth_call %s: expected upstream NOT_FOUND revert, got success 0x%x",
						label,
						upstreamOut,
					)
				}
				if localErr == nil {
					return fmt.Errorf(
						"raw eth_call %s: expected local NOT_FOUND revert, got success %v",
						label,
						localRes,
					)
				}
				expectedRevert := EncodeRevertString(ErrNotFound)
				expectedHex := "0x" + hex.EncodeToString(expectedRevert)
				if localErr.Data != expectedHex {
					return fmt.Errorf(
						"raw eth_call %s: local revert data=%v want=%s",
						label,
						localErr.Data,
						expectedHex,
					)
				}
				var dataErr rpc.DataError
				if errors.As(upstreamErr, &dataErr) {
					if ds, ok := dataErr.ErrorData().(string); ok && !strings.EqualFold(ds, expectedHex) {
						return fmt.Errorf("raw eth_call %s: upstream revert data=%s local=%s", label, ds, expectedHex)
					}
				}
				return nil
			}

			if upstreamErr != nil {
				return fmt.Errorf("raw eth_call %s upstream error: %w", label, upstreamErr)
			}
			if localErr != nil {
				return fmt.Errorf("raw eth_call %s local error: %+v", label, localErr)
			}
			localHex, ok := localRes.(string)
			if !ok {
				return fmt.Errorf("raw eth_call %s unexpected local result type %T", label, localRes)
			}
			localOut, err := hexutil.Decode(localHex)
			if err != nil {
				return fmt.Errorf("raw eth_call %s decode local hex: %w", label, err)
			}
			if !bytes.Equal(upstreamOut, localOut) {
				return fmt.Errorf(
					"raw eth_call %s ABI byte mismatch: upstreamLen=%d localLen=%d",
					label,
					len(upstreamOut),
					len(localOut),
				)
			}
			return nil
		}

		if cd, err := abis.NodeABI.Pack("getAllNodes"); err == nil {
			if err := compareEthCall("getAllNodes()", cd, false); err != nil {
				return err
			}
		}
		if len(chainNodes) > 0 {
			if cd, err := abis.NodeABI.Pack("getNode", chainNodes[0].NodeAddress); err == nil {
				if err := compareEthCall("getNode(first)", cd, false); err != nil {
					return err
				}
			}
			if cd, err := abis.StreamABI.Pack("getStreamCountOnNode", chainNodes[0].NodeAddress); err == nil {
				if err := compareEthCall("getStreamCountOnNode(first)", cd, false); err != nil {
					return err
				}
			}
		}
		if cd, err := abis.StreamABI.Pack("getStreamCount"); err == nil {
			if err := compareEthCall("getStreamCount()", cd, false); err != nil {
				return err
			}
		}
		if hasSampled {
			if cd, err := abis.StreamABI.Pack("getStream", firstSampledID); err == nil {
				if err := compareEthCall("getStream(sampled)", cd, false); err != nil {
					return err
				}
			}
		}
		var missingID [32]byte
		missingID[0] = 0xff
		missingID[31] = 0xfe
		if cd, err := abis.StreamABI.Pack("getStream", missingID); err == nil {
			if err := compareEthCall("getStream(NOT_FOUND)", cd, true); err != nil {
				return err
			}
		}
	}

	log.Infow("Parity verification PASSED",
		"pinned", opts.Pinned,
		"syncedBlock", checkBlock,
		"nodes", len(dbNodes),
		"configEntries", len(dbCfg),
		"totalStreams", dbTotal,
		"sampledStreams", opts.SampleSize,
	)
	return nil
}
