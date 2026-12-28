package registry_rpc

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/towns-protocol/towns/core/blockchain"
	"github.com/towns-protocol/towns/core/config"
	"github.com/towns-protocol/towns/core/contracts/river"
	nodecrypto "github.com/towns-protocol/towns/core/node/crypto"
	"github.com/towns-protocol/towns/core/node/infra"
	"github.com/towns-protocol/towns/core/node/nodes"
	"github.com/towns-protocol/towns/core/node/registries"
	"github.com/towns-protocol/towns/core/node/shared"
)

func openTestStore(t *testing.T) (*Store, *ContractABIs, *pgxpool.Pool) {
	t.Helper()
	dbURL := os.Getenv("TEST_REGISTRY_DB_URL")
	if dbURL == "" {
		t.Skip("set TEST_REGISTRY_DB_URL to run Postgres integration test")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })

	abis, err := LoadContractABIs()
	require.NoError(t, err)

	store := NewStore(pool, abis)
	require.NoError(t, store.InitSchema(ctx))
	_, err = pool.Exec(ctx, `
		TRUNCATE TABLE stream_nodes, stream_history, streams, nodes, operators, config_managers, config_settings, event_logs, tx_receipts, nonces, blocks, chain_meta
	`)
	require.NoError(t, err)
	return store, abis, pool
}

func submitSignedTx(
	t *testing.T,
	ctx context.Context,
	client *ethclient.Client,
	chainID uint64,
	key *ecdsa.PrivateKey,
	to common.Address,
	data []byte,
) common.Hash {
	t.Helper()
	from := crypto.PubkeyToAddress(key.PublicKey)
	nonce, err := client.PendingNonceAt(ctx, from)
	require.NoError(t, err)

	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   new(big.Int).SetUint64(chainID),
		Nonce:     nonce,
		GasTipCap: big.NewInt(1),
		GasFeeCap: big.NewInt(2),
		Gas:       500_000,
		To:        &to,
		Value:     big.NewInt(0),
		Data:      data,
	})
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(new(big.Int).SetUint64(chainID)), key)
	require.NoError(t, err)
	require.NoError(t, client.SendTransaction(ctx, signed))
	return signed.Hash()
}

func sendAndSealTx(
	t *testing.T,
	ctx context.Context,
	store *Store,
	client *ethclient.Client,
	chainID uint64,
	key *ecdsa.PrivateKey,
	to common.Address,
	data []byte,
) *types.Receipt {
	t.Helper()
	txHash := submitSignedTx(t, ctx, client, chainID, key, to, data)
	sealed, _, err := store.SealNextBlock(ctx, 0)
	require.NoError(t, err)
	require.True(t, sealed)

	receipt, err := client.TransactionReceipt(ctx, txHash)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.Equal(t, uint64(1), receipt.Status)
	return receipt
}

func TestRegistryRPC_EndToEnd(t *testing.T) {
	ctx := context.Background()
	store, abis, _ := openTestStore(t)

	const chainID = uint64(550)
	regAddr := common.HexToAddress("0x1298c03Fde548dc433a452573E36A713b38A0404")

	ownerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	ownerAddr := crypto.PubkeyToAddress(ownerKey.PublicKey)

	opKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	opAddr := crypto.PubkeyToAddress(opKey.PublicKey)

	node1Key, err := crypto.GenerateKey()
	require.NoError(t, err)
	node1Addr := crypto.PubkeyToAddress(node1Key.PublicKey)

	node2Key, err := crypto.GenerateKey()
	require.NoError(t, err)
	node2Addr := crypto.PubkeyToAddress(node2Key.PublicKey)

	require.NoError(t, store.EnsureMeta(ctx, chainID, regAddr, ownerAddr, 40_165_000, true))

	promReg := prometheus.NewRegistry()
	srv := NewServer(store, abis, nil, NewMetrics(promReg))

	intServer := httptest.NewServer(srv.InternalHandler(promReg))
	defer intServer.Close()

	pubServer := httptest.NewServer(srv.PublicHandlerWithStore(NewStore(store.Pool(), abis)))
	defer pubServer.Close()

	intClient, err := ethclient.DialContext(ctx, intServer.URL)
	require.NoError(t, err)
	defer intClient.Close()

	pubClient, err := ethclient.DialContext(ctx, pubServer.URL+"/http")
	require.NoError(t, err)
	defer pubClient.Close()

	// 1. ChainID, HeaderByNumber (latest vs explicit 0x0 — R13), Balance, /livez (R14)
	gotChainID, err := intClient.ChainID(ctx)
	require.NoError(t, err)
	require.Equal(t, chainID, gotChainID.Uint64())

	pubChainID, err := pubClient.ChainID(ctx)
	require.NoError(t, err)
	require.Equal(t, chainID, pubChainID.Uint64())

	hdrLatest, err := intClient.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(40_165_000), hdrLatest.Number.Uint64())

	hdrZero, err := intClient.HeaderByNumber(ctx, big.NewInt(0))
	require.NoError(t, err)
	require.Equal(t, uint64(0), hdrZero.Number.Uint64(), "R13: explicit block 0x0 must not alias latest")

	liveResp, err := http.Get(pubServer.URL + "/livez")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, liveResp.StatusCode)
	_ = liveResp.Body.Close()

	bal, err := intClient.BalanceAt(ctx, node1Addr, nil)
	require.NoError(t, err)
	require.True(t, bal.Sign() > 0)

	// 2. R3 regression: batch multiple txs into a single open block; receipts/logs stay hidden until SealNextBlock
	d1, err := abis.OperatorABI.Pack("approveOperator", opAddr)
	require.NoError(t, err)
	txHash1 := submitSignedTx(t, ctx, intClient, chainID, ownerKey, regAddr, d1)

	d2, err := abis.ConfigABI.Pack("approveConfigurationManager", ownerAddr)
	require.NoError(t, err)
	txHash2 := submitSignedTx(t, ctx, intClient, chainID, ownerKey, regAddr, d2)

	// Before sealing, head is still 40_165_000 and receipts are not visible yet.
	headBefore, err := intClient.BlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(40_165_000), headBefore)

	_, err = intClient.TransactionReceipt(ctx, txHash1)
	require.ErrorIs(t, err, ethereum.NotFound)

	// Seal once -> both txs land in the SAME block 40_165_001 with tx_index 0 and 1.
	sealed, sealedNum, err := store.SealNextBlock(ctx, 0)
	require.NoError(t, err)
	require.True(t, sealed)
	require.Equal(t, uint64(40_165_001), sealedNum)

	rec1, err := intClient.TransactionReceipt(ctx, txHash1)
	require.NoError(t, err)
	rec2, err := intClient.TransactionReceipt(ctx, txHash2)
	require.NoError(t, err)
	require.Equal(t, uint64(40_165_001), rec1.BlockNumber.Uint64())
	require.Equal(t, uint64(40_165_001), rec2.BlockNumber.Uint64())
	require.Equal(t, uint(0), rec1.TransactionIndex)
	require.Equal(t, uint(1), rec2.TransactionIndex)

	// Register 2 nodes
	data, err := abis.NodeABI.Pack(
		"registerNode",
		node1Addr,
		"https://river1.nodes.omega.towns.com",
		river.NodeStatus_Operational,
	)
	require.NoError(t, err)
	sendAndSealTx(t, ctx, store, intClient, chainID, opKey, regAddr, data)

	data, err = abis.NodeABI.Pack(
		"registerNode",
		node2Addr,
		"https://river2.nodes.omega.towns.com",
		river.NodeStatus_Operational,
	)
	require.NoError(t, err)
	sendAndSealTx(t, ctx, store, intClient, chainID, opKey, regAddr, data)

	// Verify public getAllNodes() & getNode() via generated Go bindings
	pubNodeReg, err := river.NewNodeRegistryV1(regAddr, pubClient)
	require.NoError(t, err)
	allNodes, err := pubNodeReg.GetAllNodes(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	require.Len(t, allNodes, 2)
	require.Equal(t, "https://river1.nodes.omega.towns.com", allNodes[0].Url)
	require.Equal(t, river.NodeStatus_Operational, allNodes[0].Status)

	n2, err := pubNodeReg.GetNode(&bind.CallOpts{Context: ctx}, node2Addr)
	require.NoError(t, err)
	require.Equal(t, node2Addr, n2.NodeAddress)

	// 3. Config set & get
	cfgKey := crypto.Keccak256Hash([]byte("stream.replicationfactor"))
	cfgVal := common.LeftPadBytes([]byte{1}, 32)
	data, err = abis.ConfigABI.Pack("setConfiguration", cfgKey, uint64(0), cfgVal)
	require.NoError(t, err)
	sendAndSealTx(t, ctx, store, intClient, chainID, ownerKey, regAddr, data)

	intCfgReg, err := river.NewRiverConfigV1(regAddr, intClient)
	require.NoError(t, err)
	allCfg, err := intCfgReg.GetAllConfiguration(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	require.Len(t, allCfg, 1)
	require.Equal(t, cfgKey, common.Hash(allCfg[0].Key))

	// 4. Allocate 2 streams + verify NOT_FOUND revert on missing stream
	streamRegInt := river.StreamRegistry.NewInstance(intClient, regAddr)
	streamRegPub := river.StreamRegistry.NewInstance(pubClient, regAddr)

	missingID := [32]byte{0xde, 0xad}
	_, err = streamRegPub.GetStreamOnLatestBlock(ctx, missingID)
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "NOT_FOUND"), "expected NOT_FOUND revert, got: %v", err)

	sid1 := [32]byte{0xa1, 0x01}
	genHash1 := crypto.Keccak256Hash([]byte("genesis-1"))
	genBytes1 := []byte("genesis-miniblock-bytes-1")
	data = river.StreamRegistry.PackAllocateStream(sid1, []common.Address{node1Addr}, genHash1, genBytes1)
	recAlloc1 := sendAndSealTx(t, ctx, store, intClient, chainID, node1Key, regAddr, data)
	require.Len(t, recAlloc1.Logs, 1)

	sid2 := [32]byte{0xa1, 0x02}
	genHash2 := crypto.Keccak256Hash([]byte("genesis-2"))
	data = river.StreamRegistry.PackAllocateStream(sid2, []common.Address{node1Addr}, genHash2, []byte("genesis-2"))
	recAlloc2 := sendAndSealTx(t, ctx, store, intClient, chainID, node1Key, regAddr, data)
	snapBlockBeforeRemove := recAlloc2.BlockNumber.Uint64()

	// Verify GetStreamWithGenesis returns genesis bytes before mb 1
	st1, gh1, gb1, err := streamRegPub.GetStreamWithGenesis(ctx, sid1, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(0), st1.LastMiniblockNum)
	require.Equal(t, genHash1, gh1)
	require.Equal(t, genBytes1, gb1)

	// 5. SetStreamLastMiniblockBatch: 1 valid (0->1) + 1 invalid BAD_ARG
	mb1Hash := crypto.Keccak256Hash([]byte("mb-1"))
	batch := []river.SetMiniblock{
		{
			StreamId:          sid1,
			PrevMiniBlockHash: genHash1,
			LastMiniblockHash: mb1Hash,
			LastMiniblockNum:  1,
			IsSealed:          false,
		},
		{
			StreamId:          sid2,
			PrevMiniBlockHash: crypto.Keccak256Hash([]byte("wrong-prev")),
			LastMiniblockHash: crypto.Keccak256Hash([]byte("bad-mb")),
			LastMiniblockNum:  1,
			IsSealed:          false,
		},
	}
	data = river.StreamRegistry.PackSetStreamLastMiniblockBatch(batch)
	// A committed write in the open block must remain invisible until sealing.
	batchHash := submitSignedTx(t, ctx, intClient, chainID, node1Key, regAddr, data)
	checkOld := func(latest bool) {
		st, _, gen, err := store.GetStreamWithGenesis(ctx, sid1, snapBlockBeforeRemove, latest)
		require.NoError(t, err)
		require.Equal(t, *st1, st)
		require.Equal(t, genBytes1, gen)
		list, _, err := store.GetPaginatedStreams(ctx, 0, 2, snapBlockBeforeRemove, latest)
		require.NoError(t, err)
		require.Len(t, list, 2)
		require.Equal(t, *st1, list[0].Stream)
		page, err := store.GetPaginatedStreamsOnNode(ctx, node1Addr, 0, 2, snapBlockBeforeRemove, latest)
		require.NoError(t, err)
		require.Len(t, page, 2)
		require.Equal(t, *st1, page[0].Stream)
	}
	checkOld(true)
	_, err = store.GetStream(ctx, sid1, snapBlockBeforeRemove+1, false)
	require.ErrorContains(t, err, "not sealed")
	sealed, _, err = store.SealNextBlock(ctx, 0)
	require.NoError(t, err)
	require.True(t, sealed)
	recBatch, err := intClient.TransactionReceipt(ctx, batchHash)
	require.NoError(t, err)
	checkOld(false)
	require.Len(t, recBatch.Logs, 2)

	failedEv, err := river.StreamRegistry.UnpackStreamLastMiniblockUpdateFailedEvent(recBatch.Logs[0])
	require.NoError(t, err)
	require.Equal(t, sid2, failedEv.StreamId)
	require.Equal(t, "BAD_ARG", failedEv.Reason)

	updEv, err := river.StreamRegistry.UnpackStreamUpdatedEvent(recBatch.Logs[1])
	require.NoError(t, err)
	parsedUpds, err := river.ParseStreamUpdatedEvent(updEv)
	require.NoError(t, err)
	require.Len(t, parsedUpds, 1)
	require.Equal(t, sid1, [32]byte(parsedUpds[0].GetStreamId()))

	// Verify genesis bytes cleared on 0->1 transition
	st1After, _, gb1After, err := streamRegPub.GetStreamWithGenesis(ctx, sid1, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(1), st1After.LastMiniblockNum)
	require.Equal(t, mb1Hash, common.Hash(st1After.LastMiniblockHash))
	require.Empty(t, gb1After)

	// 6. R2 regression: Placement update (setStreamReplicationFactor) moves sid1 off node1 -> node2.
	// Historical snapshot at snapBlockBeforeRemove MUST still see BOTH sid1 & sid2 on node1!
	data = river.StreamRegistry.PackSetStreamReplicationFactor([]river.SetStreamReplicationFactor{
		{
			StreamId:          sid1,
			Nodes:             []common.Address{node2Addr},
			ReplicationFactor: 1,
		},
	})
	recPlace := sendAndSealTx(t, ctx, store, intClient, chainID, ownerKey, regAddr, data)
	placeBlock := recPlace.BlockNumber.Uint64()
	checkOld(false)

	// Historical GetStreamOnBlock(sid1, placeBlock-1) returns OLD node [node1Addr]
	oldSt, err := streamRegInt.GetStreamOnBlock(ctx, sid1, blockchain.BlockNumber(placeBlock-1))
	require.NoError(t, err)
	require.Equal(t, []common.Address{node1Addr}, oldSt.Nodes)

	// Historical GetStreamCountOnNode & GetPaginatedStreamsOnNode at snapBlockBeforeRemove still see BOTH streams!
	histCount, err := streamRegInt.GetStreamCountOnNode(ctx, blockchain.BlockNumber(snapBlockBeforeRemove), node1Addr)
	require.NoError(t, err)
	require.Equal(t, int64(2), histCount)

	histPage, err := streamRegInt.GetPaginatedStreamsOnNode(
		ctx,
		blockchain.BlockNumber(snapBlockBeforeRemove),
		node1Addr,
		0,
		10,
	)
	require.NoError(t, err)
	require.Len(t, histPage, 2)
	require.Equal(t, sid1, histPage[0].Id)
	require.Equal(t, sid2, histPage[1].Id)

	// Latest view sees only sid2 on node1 and sid1 on node2.
	curCountN1, err := streamRegInt.GetStreamCountOnNode(ctx, 0, node1Addr)
	require.NoError(t, err)
	require.Equal(t, int64(1), curCountN1)

	n1Streams, err := streamRegInt.GetPaginatedStreamsOnNode(ctx, 0, node1Addr, 0, 10)
	require.NoError(t, err)
	require.Len(t, n1Streams, 1)
	require.Equal(t, sid2, n1Streams[0].Id)

	n2Streams, err := streamRegInt.GetPaginatedStreamsOnNode(ctx, 0, node2Addr, 0, 10)
	require.NoError(t, err)
	require.Len(t, n2Streams, 1)
	require.Equal(t, sid1, n2Streams[0].Id)

	// 7. R4 regression: ExportSnapshot must refuse when write_enabled=true without Force=true
	_, err = ExportSnapshot(ctx, store, abis, ExportOptions{
		RPCURL:       intServer.URL,
		RegistryAddr: regAddr,
		Force:        false,
	}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "write_enabled=true")

	// 8. Public listener MUST reject writes
	rawReq := `{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0x00"]}`
	resp, err := http.Post(pubServer.URL, "application/json", bytes.NewBufferString(rawReq))
	require.NoError(t, err)
	defer resp.Body.Close()
	var parsedResp rpcResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&parsedResp))
	require.NotNil(t, parsedResp.Error)
	require.Equal(t, -32601, parsedResp.Error.Code)

	// 9. R12: SealNextBlock SQL idle-time check advances block once interval has elapsed
	time.Sleep(15 * time.Millisecond)
	ticked, newHead, err := store.SealNextBlock(ctx, 5*time.Millisecond)
	require.NoError(t, err)
	require.True(t, ticked)
	require.Equal(t, placeBlock+1, newHead)
}

// TestRegistryRPC_RealRiverNodeClients (R8) exercises the REAL production Go callers:
// crypto.NewBlockchain (real TransactionPool + real ChainMonitor),
// registries.NewRiverRegistryContract (AllocateStream, AddStream, SetStreamLastMiniblockBatch,
// ForAllStreams single & parallel, ForAllStreamsOnNode, OnStreamEvent),
// crypto.NewOnChainConfig, and nodes.LoadNodeRegistry directly against registry-rpc.
func TestRegistryRPC_RealRiverNodeClients(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	store, abis, _ := openTestStore(t)

	const chainID = uint64(550)
	regAddr := common.HexToAddress("0x1298c03Fde548dc433a452573E36A713b38A0404")

	ownerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	ownerAddr := crypto.PubkeyToAddress(ownerKey.PublicKey)

	nodeWallet, err := nodecrypto.NewWallet(ctx)
	require.NoError(t, err)

	require.NoError(t, store.EnsureMeta(ctx, chainID, regAddr, ownerAddr, 40_200_000, true))

	// Bootstrap operator + node + config directly via SQL so nodeWallet is registered before NewBlockchain starts.
	_, err = store.Pool().Exec(ctx, `INSERT INTO operators (operator_address) VALUES ($1)`, ownerAddr.Bytes())
	require.NoError(t, err)
	_, err = store.Pool().Exec(ctx, `
		INSERT INTO nodes (node_address, operator, url, status, permanent_index)
		VALUES ($1, $2, $3, $4, 1)
	`, nodeWallet.Address.Bytes(), ownerAddr.Bytes(), "https://river1.nodes.omega.towns.com", int16(river.NodeStatus_Operational))
	require.NoError(t, err)
	cfgKey := crypto.Keccak256Hash([]byte("stream.replicationfactor"))
	_, err = store.Pool().Exec(ctx, `
		INSERT INTO config_settings (key, block_number, value) VALUES ($1, 0, $2)
	`, cfgKey[:], common.LeftPadBytes([]byte{1}, 32))
	require.NoError(t, err)

	promReg := prometheus.NewRegistry()
	srv := NewServer(store, abis, nil, NewMetrics(promReg))
	intServer := httptest.NewServer(srv.InternalHandler(promReg))
	defer intServer.Close()

	// Run background block sealer at 50ms cadence to drive real ChainMonitor + TxPool receipts.
	go func() {
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _, _ = store.SealNextBlock(ctx, 40*time.Millisecond)
			}
		}
	}()

	chainCfg := &config.ChainConfig{
		NetworkUrl:  intServer.URL,
		ChainId:     chainID,
		BlockTimeMs: 50,
	}
	metricsFactory := infra.NewMetricsFactory(promReg, "test", "registry_rpc")
	bc, err := nodecrypto.NewBlockchain(ctx, chainCfg, nodeWallet, metricsFactory, nil)
	require.NoError(t, err)
	defer bc.Close()

	regContract, err := registries.NewRiverRegistryContract(
		ctx,
		bc,
		&config.ContractConfig{Address: regAddr},
		&config.RiverRegistryConfig{PageSize: 2, ParallelReaders: 1},
	)
	require.NoError(t, err)

	// 1. Real OnChainConfig loads from registry-rpc
	onChainCfg, err := nodecrypto.NewOnChainConfig(ctx, bc.Client, regAddr, bc.InitialBlockNum, bc.ChainMonitor)
	require.NoError(t, err)
	require.Equal(t, uint64(1), onChainCfg.Get().ReplicationFactor)

	// 2. Real LoadNodeRegistry loads from registry-rpc
	nodeReg, err := nodes.LoadNodeRegistry(
		ctx, regContract, nodeWallet.Address, bc.InitialBlockNum, bc.ChainMonitor, onChainCfg,
		http.DefaultClient, http.DefaultClient, nil,
	)
	require.NoError(t, err)
	rec, err := nodeReg.GetNode(nodeWallet.Address)
	require.NoError(t, err)
	require.Equal(t, "https://river1.nodes.omega.towns.com", rec.Url())

	// 3. Subscribe OnStreamEvent via real ChainMonitor (allocated, created, lastMB, placement)
	var seenAlloc atomic.Int32
	var seenCreate atomic.Int32
	var seenMB atomic.Int32
	err = regContract.OnStreamEvent(
		ctx,
		bc.InitialBlockNum+1,
		func(ctx context.Context, e *river.StreamState) { seenAlloc.Add(1) },
		func(ctx context.Context, e *river.StreamState) { seenCreate.Add(1) },
		func(ctx context.Context, e *river.StreamMiniblockUpdate) { seenMB.Add(1) },
		func(ctx context.Context, e *river.StreamState) {},
	)
	require.NoError(t, err)

	// 4. Real AllocateStream via real TxPool -> waited through real ChainMonitor receipt!
	var sid1 shared.StreamId
	sid1[0] = 0xa1
	sid1[1] = 0x11
	genHash := crypto.Keccak256Hash([]byte("real-gen-1"))
	err = regContract.AllocateStream(
		ctx,
		sid1,
		[]common.Address{nodeWallet.Address},
		genHash,
		[]byte("genesis-payload"),
	)
	require.NoError(t, err)

	// 5. Real AddStream (sealed media stream) via real TxPool
	var sid2 shared.StreamId
	sid2[0] = 0x77
	sid2[1] = 0x22
	mediaHash := crypto.Keccak256Hash([]byte("media-1"))
	err = regContract.AddStream(ctx, sid2, []common.Address{nodeWallet.Address}, mediaHash, mediaHash, 3, true)
	require.NoError(t, err)

	// 6. Real SetStreamLastMiniblockBatch via real TxPool (1 valid + 1 BAD_ARG)
	mb1Hash := crypto.Keccak256Hash([]byte("real-mb-1"))
	success, invalid, failed, err := regContract.SetStreamLastMiniblockBatch(ctx, []river.SetMiniblock{
		{
			StreamId:          sid1,
			PrevMiniBlockHash: genHash,
			LastMiniblockHash: mb1Hash,
			LastMiniblockNum:  1,
			IsSealed:          false,
		},
		{
			StreamId:          sid1,
			PrevMiniBlockHash: crypto.Keccak256Hash([]byte("stale")),
			LastMiniblockHash: crypto.Keccak256Hash([]byte("stale-next")),
			LastMiniblockNum:  2,
			IsSealed:          false,
		},
	})
	require.NoError(t, err)
	require.Equal(t, []shared.StreamId{sid1}, success)
	require.Equal(t, []shared.StreamId{sid1}, invalid)
	require.Empty(t, failed)

	// 7. Wait for real ChainMonitor OnStreamEvent callbacks to fire
	require.Eventually(t, func() bool {
		return seenAlloc.Load() >= 1 && seenCreate.Load() >= 1 && seenMB.Load() >= 1
	}, 5*time.Second, 25*time.Millisecond, "expected real ChainMonitor to deliver Allocate, Create, and LastMiniblockBatchUpdated events")

	// 8. Real ForAllStreams (single-reader & parallel-reader) + ForAllStreamsOnNode
	headNum, err := bc.GetBlockNumber(ctx)
	require.NoError(t, err)

	var singleCount int
	err = regContract.ForAllStreams(ctx, headNum, func(s *river.StreamWithId) bool {
		singleCount++
		return true
	})
	require.NoError(t, err)
	require.Equal(t, 2, singleCount)

	regContract.Settings.ParallelReaders = 4
	var parCount int
	err = regContract.ForAllStreamsOnNode(ctx, headNum, nodeWallet.Address, func(s *river.StreamWithId) bool {
		parCount++
		return true
	})
	require.NoError(t, err)
	require.Equal(t, 2, parCount)
}

func TestParseBlockTagAndABIs(t *testing.T) {
	b, isLatest, err := parseBlockTag(json.RawMessage(`"latest"`))
	require.NoError(t, err)
	require.True(t, isLatest)
	require.Equal(t, uint64(0), b)

	b, isLatest, err = parseBlockTag(json.RawMessage(`"0x0"`))
	require.NoError(t, err)
	require.False(t, isLatest)
	require.Equal(t, uint64(0), b)

	b, isLatest, err = parseBlockTag(json.RawMessage(`"earliest"`))
	require.NoError(t, err)
	require.False(t, isLatest)
	require.Equal(t, uint64(0), b)

	b, isLatest, err = parseBlockTag(json.RawMessage(`"0x264db7b"`))
	require.NoError(t, err)
	require.False(t, isLatest)
	require.Equal(t, uint64(0x264db7b), b)

	b, isLatest, err = parseBlockTag(json.RawMessage(`{"blockNumber":"0x10"}`))
	require.NoError(t, err)
	require.False(t, isLatest)
	require.Equal(t, uint64(16), b)

	abis, err := LoadContractABIs()
	require.NoError(t, err)
	require.NotEmpty(t, abis.Methods)
	rev := EncodeRevertString(ErrNotFound)
	require.Equal(t, []byte{0x08, 0xc3, 0x79, 0xa0}, rev[:4])
}

// TestSealedVsPendingNonce (R19) verifies eth_getTransactionCount distinguishes
// "latest" (sealed head) from "pending" (including open-block txs).
func TestSealedVsPendingNonce(t *testing.T) {
	ctx := context.Background()
	store, abis, _ := openTestStore(t)

	const chainID = uint64(550)
	regAddr := common.HexToAddress("0x1298c03Fde548dc433a452573E36A713b38A0404")
	ownerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	ownerAddr := crypto.PubkeyToAddress(ownerKey.PublicKey)
	opAddr := common.HexToAddress("0x0000000000000000000000000000000000000001")

	require.NoError(t, store.EnsureMeta(ctx, chainID, regAddr, ownerAddr, 100, true))
	srv := NewServer(store, abis, nil, nil)
	ts := httptest.NewServer(srv.InternalHandler(nil))
	defer ts.Close()

	client, err := ethclient.DialContext(ctx, ts.URL)
	require.NoError(t, err)
	defer client.Close()

	data, err := abis.OperatorABI.Pack("approveOperator", opAddr)
	require.NoError(t, err)
	submitSignedTx(t, ctx, client, chainID, ownerKey, regAddr, data)

	latestNonce, err := client.NonceAt(ctx, ownerAddr, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(0), latestNonce, "sealed nonce must not include unsealed open-block tx")

	pendingNonce, err := client.PendingNonceAt(ctx, ownerAddr)
	require.NoError(t, err)
	require.Equal(t, uint64(1), pendingNonce, "pending nonce must include open-block tx")

	sealed, _, err := store.SealNextBlock(ctx, 0)
	require.NoError(t, err)
	require.True(t, sealed)

	latestAfterSeal, err := client.NonceAt(ctx, ownerAddr, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(1), latestAfterSeal)
}

// TestTombstonedPaginationStability verifies that append-only stream_nodes tombstones
// preserve exact creation ordering and historical block reads without ever reordering live slots.
func TestTombstonedPaginationStability(t *testing.T) {
	ctx := context.Background()
	store, abis, _ := openTestStore(t)

	const chainID = uint64(550)
	regAddr := common.HexToAddress("0x1298c03Fde548dc433a452573E36A713b38A0404")
	ownerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	ownerAddr := crypto.PubkeyToAddress(ownerKey.PublicKey)
	opKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	opAddr := crypto.PubkeyToAddress(opKey.PublicKey)
	node1Key, err := crypto.GenerateKey()
	require.NoError(t, err)
	node1Addr := crypto.PubkeyToAddress(node1Key.PublicKey)
	node2Addr := common.HexToAddress("0x0000000000000000000000000000000000000022")

	require.NoError(t, store.EnsureMeta(ctx, chainID, regAddr, ownerAddr, 100, true))
	srv := NewServer(store, abis, nil, nil)
	ts := httptest.NewServer(srv.InternalHandler(nil))
	defer ts.Close()

	client, err := ethclient.DialContext(ctx, ts.URL)
	require.NoError(t, err)
	defer client.Close()

	d, _ := abis.OperatorABI.Pack("approveOperator", opAddr)
	sendAndSealTx(t, ctx, store, client, chainID, ownerKey, regAddr, d)
	d, _ = abis.ConfigABI.Pack("approveConfigurationManager", ownerAddr)
	sendAndSealTx(t, ctx, store, client, chainID, ownerKey, regAddr, d)
	d, _ = abis.NodeABI.Pack("registerNode", node1Addr, "https://n1.test", river.NodeStatus_Operational)
	sendAndSealTx(t, ctx, store, client, chainID, opKey, regAddr, d)
	d, _ = abis.NodeABI.Pack("registerNode", node2Addr, "https://n2.test", river.NodeStatus_Operational)
	sendAndSealTx(t, ctx, store, client, chainID, opKey, regAddr, d)

	// Allocate 5 streams on node1.
	var sids [5][32]byte
	for i := 0; i < 5; i++ {
		sids[i][0] = 0xa1
		sids[i][1] = byte(i + 1)
		gh := crypto.Keccak256Hash([]byte{byte(i + 1)})
		data := river.StreamRegistry.PackAllocateStream(sids[i], []common.Address{node1Addr}, gh, []byte("g"))
		sendAndSealTx(t, ctx, store, client, chainID, node1Key, regAddr, data)
	}
	headBeforeMove, err := store.HeadBlock(ctx)
	require.NoError(t, err)

	// Move sids[1] and sids[3] off node1 -> creates 2 append-only tombstones.
	data := river.StreamRegistry.PackSetStreamReplicationFactor([]river.SetStreamReplicationFactor{
		{StreamId: sids[1], Nodes: []common.Address{node2Addr}, ReplicationFactor: 1},
		{StreamId: sids[3], Nodes: []common.Address{node2Addr}, ReplicationFactor: 1},
	})
	sendAndSealTx(t, ctx, store, client, chainID, ownerKey, regAddr, data)

	hasTomb, err := store.nodeHasTombstones(ctx, node1Addr)
	require.NoError(t, err)
	require.True(t, hasTomb)

	// Historical block read BEFORE removal still sees all 5 streams in original order.
	histCount, err := store.GetStreamCountOnNode(ctx, node1Addr, headBeforeMove.Number, false)
	require.NoError(t, err)
	require.Equal(t, uint64(5), histCount)
	histPage, err := store.GetPaginatedStreamsOnNode(ctx, node1Addr, 0, 5, headBeforeMove.Number, false)
	require.NoError(t, err)
	require.Len(t, histPage, 5)
	for i := 0; i < 5; i++ {
		require.Equal(t, sids[i], histPage[i].Id)
	}

	// Latest subquery pagination returns exact remaining 3 streams in strictly preserved order.
	page, err := store.GetPaginatedStreamsOnNode(ctx, node1Addr, 1, 3, 0, true)
	require.NoError(t, err)
	require.Len(t, page, 2)
	require.Equal(t, sids[2], page[0].Id)
	require.Equal(t, sids[4], page[1].Id)

	// Append a new stream after tombstones; order remains strictly monotonic.
	recentSid := [32]byte{0xa1, 0x99}
	recentGH := crypto.Keccak256Hash([]byte("recent-stream"))
	sendAndSealTx(t, ctx, store, client, chainID, node1Key, regAddr,
		river.StreamRegistry.PackAllocateStream(recentSid, []common.Address{node1Addr}, recentGH, []byte("g-recent")))

	latestPage, err := store.GetPaginatedStreamsOnNode(ctx, node1Addr, 0, 10, 0, true)
	require.NoError(t, err)
	require.Len(t, latestPage, 4)
	require.Equal(t, sids[0], latestPage[0].Id)
	require.Equal(t, sids[2], latestPage[1].Id)
	require.Equal(t, sids[4], latestPage[2].Id)
	require.Equal(t, recentSid, latestPage[3].Id)
}

// TestPublicHardeningAndAdminValidation verifies:
// - Public batch size cap (>20 rejected on public, accepted on internal)
// - Public /health redacts internal metadata (writeEnabled)
// - Public TTL cache serves getAllNodes and invalidates on write
// - Admin validation reverts match Solidity (updateNodeUrl unchanged, setConfiguration empty/maxBlock,
// removeConfigurationManager zero)
// - Duplicate stream ALREADY_EXISTS revert through TransactionPool does not advance nonce
func TestPublicHardeningAndAdminValidation(t *testing.T) {
	ctx := context.Background()
	store, abis, _ := openTestStore(t)

	const chainID = uint64(550)
	regAddr := common.HexToAddress("0x1298c03Fde548dc433a452573E36A713b38A0404")
	ownerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	ownerAddr := crypto.PubkeyToAddress(ownerKey.PublicKey)
	opKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	opAddr := crypto.PubkeyToAddress(opKey.PublicKey)
	nodeWallet, err := nodecrypto.NewWallet(ctx)
	require.NoError(t, err)
	nodeAddr := nodeWallet.Address

	require.NoError(t, store.EnsureMeta(ctx, chainID, regAddr, ownerAddr, 100, true))
	srv := NewServer(store, abis, nil, nil)
	srv.SetCacheTTL(5 * time.Second)
	intSrv := httptest.NewServer(srv.InternalHandler(nil))
	defer intSrv.Close()
	pubSrv := httptest.NewServer(srv.PublicHandler())
	defer pubSrv.Close()

	// 1. Public /health must not leak writeEnabled; internal /health includes it.
	pubResp, err := http.Get(pubSrv.URL + "/health")
	require.NoError(t, err)
	pubBody := string(mustReadAll(t, pubResp))
	_ = pubResp.Body.Close()
	require.Equal(t, http.StatusOK, pubResp.StatusCode)
	require.Contains(t, pubBody, `"status":"ok"`)
	require.NotContains(t, pubBody, "writeEnabled")

	intResp, err := http.Get(intSrv.URL + "/health")
	require.NoError(t, err)
	intBody := string(mustReadAll(t, intResp))
	_ = intResp.Body.Close()
	require.Equal(t, http.StatusOK, intResp.StatusCode)
	require.Contains(t, intBody, "writeEnabled")

	// 2. Public batch cap: 21 calls rejected on public, accepted on internal; 20 accepted on public.
	makeBatch := func(n int) []byte {
		reqs := make([]map[string]any, n)
		for i := 0; i < n; i++ {
			reqs[i] = map[string]any{"jsonrpc": "2.0", "id": i + 1, "method": "eth_chainId", "params": []any{}}
		}
		b, _ := json.Marshal(reqs)
		return b
	}
	postBatch := func(url string, n int) string {
		r, err := http.Post(url, "application/json", bytes.NewReader(makeBatch(n)))
		require.NoError(t, err)
		defer r.Body.Close()
		return string(mustReadAll(t, r))
	}
	require.Contains(t, postBatch(pubSrv.URL, 21), "invalid batch size")
	require.NotContains(t, postBatch(pubSrv.URL, 20), "invalid batch size")
	require.NotContains(t, postBatch(intSrv.URL, 25), "invalid batch size")

	// 3. Setup operator, config manager, node.
	client, err := ethclient.DialContext(ctx, intSrv.URL)
	require.NoError(t, err)
	defer client.Close()

	d, _ := abis.OperatorABI.Pack("approveOperator", opAddr)
	sendAndSealTx(t, ctx, store, client, chainID, ownerKey, regAddr, d)
	d, _ = abis.ConfigABI.Pack("approveConfigurationManager", ownerAddr)
	sendAndSealTx(t, ctx, store, client, chainID, ownerKey, regAddr, d)
	d, _ = abis.NodeABI.Pack("registerNode", nodeAddr, "https://node1.cache.test", river.NodeStatus_Operational)
	sendAndSealTx(t, ctx, store, client, chainID, opKey, regAddr, d)

	// 4. Public TTL cache serves getAllNodes and invalidates on write tx.
	pubClient, err := ethclient.DialContext(ctx, pubSrv.URL)
	require.NoError(t, err)
	defer pubClient.Close()
	pubNodeReg, err := river.NewNodeRegistryV1(regAddr, pubClient)
	require.NoError(t, err)

	nodes1, err := pubNodeReg.GetAllNodes(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	require.Len(t, nodes1, 1)
	require.Equal(t, "https://node1.cache.test", nodes1[0].Url)

	// Update URL -> cache invalidates immediately on write tx.
	d, _ = abis.NodeABI.Pack("updateNodeUrl", nodeAddr, "https://node1-updated.cache.test")
	sendAndSealTx(t, ctx, store, client, chainID, opKey, regAddr, d)

	nodes2, err := pubNodeReg.GetAllNodes(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	require.Equal(t, "https://node1-updated.cache.test", nodes2[0].Url)

	// 5. Admin validation reverts (and verify nonce stays intact on revert).
	sendExpectRevert := func(key *ecdsa.PrivateKey, calldata []byte, expectedReason string) {
		t.Helper()
		from := crypto.PubkeyToAddress(key.PublicKey)
		nonceBefore, err := client.PendingNonceAt(ctx, from)
		require.NoError(t, err)
		tx := types.NewTx(&types.DynamicFeeTx{
			ChainID:   new(big.Int).SetUint64(chainID),
			Nonce:     nonceBefore,
			GasTipCap: big.NewInt(1),
			GasFeeCap: big.NewInt(1),
			Gas:       500000,
			To:        &regAddr,
			Data:      calldata,
		})
		signed, err := types.SignTx(tx, types.LatestSignerForChainID(new(big.Int).SetUint64(chainID)), key)
		require.NoError(t, err)
		err = client.SendTransaction(ctx, signed)
		require.Error(t, err)
		require.Contains(t, err.Error(), expectedReason)
		nonceAfter, err := client.PendingNonceAt(ctx, from)
		require.NoError(t, err)
		require.Equal(t, nonceBefore, nonceAfter, "nonce must not advance on revert")
	}

	// updateNodeUrl with unchanged URL -> BAD_ARG
	d, _ = abis.NodeABI.Pack("updateNodeUrl", nodeAddr, "https://node1-updated.cache.test")
	sendExpectRevert(opKey, d, ErrBadArg)
	// removeConfigurationManager(0x0) -> BAD_ARG
	d, _ = abis.ConfigABI.Pack("removeConfigurationManager", common.Address{})
	sendExpectRevert(ownerKey, d, ErrBadArg)
	// setConfiguration with empty value -> BAD_ARG
	cfgKey := crypto.Keccak256Hash([]byte("test.key"))
	d, _ = abis.ConfigABI.Pack("setConfiguration", [32]byte(cfgKey), uint64(1), []byte{})
	sendExpectRevert(ownerKey, d, ErrBadArg)
	// setConfiguration with maxUint64 block -> BAD_ARG
	d, _ = abis.ConfigABI.Pack("setConfiguration", [32]byte(cfgKey), uint64(math.MaxUint64), []byte{0x01})
	sendExpectRevert(ownerKey, d, ErrBadArg)

	// 6. Duplicate stream ALREADY_EXISTS through real RiverRegistryContract + TransactionPool.
	nodeMetrics := infra.NewMetricsFactory(prometheus.NewRegistry(), "river", "test")
	bc, err := nodecrypto.NewBlockchain(ctx, &config.ChainConfig{
		NetworkUrl:  intSrv.URL,
		ChainId:     chainID,
		BlockTimeMs: 50,
	}, nodeWallet, nodeMetrics, nil)
	require.NoError(t, err)
	defer bc.Close()

	// Background block sealer for the TransactionPool receipt waiter.
	sealCtx, cancelSeal := context.WithCancel(ctx)
	defer cancelSeal()
	go func() {
		tk := time.NewTicker(30 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-sealCtx.Done():
				return
			case <-tk.C:
				_, _, _ = store.SealNextBlock(sealCtx, 0)
			}
		}
	}()

	regContract, err := registries.NewRiverRegistryContract(
		ctx,
		bc,
		&config.ContractConfig{Address: regAddr},
		&config.RiverRegistryConfig{
			PageSize: 100,
		},
	)
	require.NoError(t, err)

	var dupID shared.StreamId
	dupID[0] = 0xa1
	dupID[1] = 0x42
	genHash := crypto.Keccak256Hash([]byte("dup-genesis"))
	require.NoError(t, regContract.AllocateStream(ctx, dupID, []common.Address{nodeAddr}, genHash, []byte("gen")))

	// Second allocation of the same stream ID MUST fail with ALREADY_EXISTS and leave nonce usable for a fresh stream.
	err = regContract.AllocateStream(ctx, dupID, []common.Address{nodeAddr}, genHash, []byte("gen"))
	require.Error(t, err)
	require.Contains(t, err.Error(), ErrAlreadyExists)

	var freshID shared.StreamId
	freshID[0] = 0xa1
	freshID[1] = 0x43
	require.NoError(t, regContract.AllocateStream(ctx, freshID, []common.Address{nodeAddr}, genHash, []byte("gen2")))
}

// TestFollowLogs_MissingTrieNodeFallback (R17) verifies FollowLogs survives a non-archive
// upstream RPC returning "missing trie node" for historical eth_call blocks.
func TestFollowLogs_MissingTrieNodeFallback(t *testing.T) {
	dbURL := os.Getenv("TEST_REGISTRY_DB_URL")
	if dbURL == "" {
		t.Skip("set TEST_REGISTRY_DB_URL to run Postgres integration test")
	}

	ctx := context.Background()
	abis, err := LoadContractABIs()
	require.NoError(t, err)

	// Use two isolated schemas in the test DB: src (upstream chain) and dst (follower DB).
	srcPool, err := pgxpool.New(ctx, dbURL)
	require.NoError(t, err)
	defer srcPool.Close()

	_, err = srcPool.Exec(
		ctx,
		`DROP SCHEMA IF EXISTS test_src CASCADE; DROP SCHEMA IF EXISTS test_dst CASCADE; CREATE SCHEMA test_src; CREATE SCHEMA test_dst;`,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = srcPool.Exec(
			context.Background(),
			`DROP SCHEMA IF EXISTS test_src CASCADE; DROP SCHEMA IF EXISTS test_dst CASCADE;`,
		)
	})

	openSchema := func(schema string) *pgxpool.Pool {
		cfg, err := pgxpool.ParseConfig(dbURL)
		require.NoError(t, err)
		cfg.ConnConfig.RuntimeParams["search_path"] = schema
		p, err := pgxpool.NewWithConfig(ctx, cfg)
		require.NoError(t, err)
		t.Cleanup(func() { p.Close() })
		return p
	}

	srcStore := NewStore(openSchema("test_src"), abis)
	require.NoError(t, srcStore.InitSchema(ctx))
	dstStore := NewStore(openSchema("test_dst"), abis)
	require.NoError(t, dstStore.InitSchema(ctx))

	const chainID = uint64(550)
	regAddr := common.HexToAddress("0x1298c03Fde548dc433a452573E36A713b38A0404")
	ownerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	ownerAddr := crypto.PubkeyToAddress(ownerKey.PublicKey)
	opKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	opAddr := crypto.PubkeyToAddress(opKey.PublicKey)
	nodeKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	nodeAddr := crypto.PubkeyToAddress(nodeKey.PublicKey)

	require.NoError(t, srcStore.EnsureMeta(ctx, chainID, regAddr, ownerAddr, 1000, true))
	srcSrv := NewServer(srcStore, abis, nil, nil)
	srcHTTP := httptest.NewServer(srcSrv.InternalHandler(nil))
	defer srcHTTP.Close()

	// Proxy that rejects any eth_call with an explicit historical block tag with "missing trie node".
	pruningProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Method == "eth_call" {
			var params []json.RawMessage
			if err := json.Unmarshal(req.Params, &params); err == nil && len(params) >= 2 {
				var tag string
				if err := json.Unmarshal(params[1], &tag); err == nil && strings.HasPrefix(tag, "0x") {
					writeJSON(w, rpcResponse{
						JSONRPC: "2.0",
						ID:      req.ID,
						Error:   &rpcError{Code: -32000, Message: "missing trie node 0xdeadbeef (path )"},
					})
					return
				}
			}
		}
		raw, _ := json.Marshal(req)
		resp, err := http.Post(srcHTTP.URL, "application/json", bytes.NewReader(raw))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustReadAll(t, resp))
	}))
	defer pruningProxy.Close()

	// Initial export at block 1000 (0 streams) through the pruning proxy (--pinned=false).
	_, err = ExportSnapshot(ctx, dstStore, abis, ExportOptions{
		RPCURL:       pruningProxy.URL,
		RegistryAddr: regAddr,
		Pinned:       false,
	}, nil)
	require.NoError(t, err)

	// Now mutate upstream chain (approve operator, register node, allocate mb==0 stream, advance mb 0->1).
	srcClient, err := ethclient.DialContext(ctx, srcHTTP.URL)
	require.NoError(t, err)
	defer srcClient.Close()

	d, _ := abis.OperatorABI.Pack("approveOperator", opAddr)
	sendAndSealTx(t, ctx, srcStore, srcClient, chainID, ownerKey, regAddr, d)
	d, _ = abis.NodeABI.Pack("registerNode", nodeAddr, "https://river1.pruned.test", river.NodeStatus_Operational)
	sendAndSealTx(t, ctx, srcStore, srcClient, chainID, opKey, regAddr, d)

	sidA := [32]byte{0xa1, 0xaa}
	genA := crypto.Keccak256Hash([]byte("genA"))
	sendAndSealTx(t, ctx, srcStore, srcClient, chainID, nodeKey, regAddr,
		river.StreamRegistry.PackAllocateStream(sidA, []common.Address{nodeAddr}, genA, []byte("genesis-A-bytes")))

	sidB := [32]byte{0xa1, 0xbb}
	genB := crypto.Keccak256Hash([]byte("genB"))
	sendAndSealTx(t, ctx, srcStore, srcClient, chainID, nodeKey, regAddr,
		river.StreamRegistry.PackAllocateStream(sidB, []common.Address{nodeAddr}, genB, []byte("genesis-B-bytes")))
	mb1B := crypto.Keccak256Hash([]byte("mb1B"))
	sendAndSealTx(t, ctx, srcStore, srcClient, chainID, nodeKey, regAddr,
		river.StreamRegistry.PackSetStreamLastMiniblockBatch([]river.SetMiniblock{{
			StreamId:          sidB,
			PrevMiniBlockHash: genB,
			LastMiniblockHash: mb1B,
			LastMiniblockNum:  1,
		}}))

	t.Run("confirmations", func(t *testing.T) {
		head, err := srcClient.BlockNumber(ctx)
		require.NoError(t, err)
		for _, tc := range []struct{ lag, want uint64 }{{head + 1, 1000}, {3, head - 3}} {
			synced, err := FollowLogs(ctx, dstStore, abis, pruningProxy.URL, regAddr, true, tc.lag, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, synced)
			meta, err := dstStore.GetMeta(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, meta.LastSyncedBlock)
		}
	})
	// FollowLogs through the pruning proxy MUST succeed via latest fallback!
	syncedBlock, err := FollowLogs(ctx, dstStore, abis, pruningProxy.URL, regAddr, true, 0, nil)
	require.NoError(t, err)
	require.Greater(t, syncedBlock, uint64(1000))

	// Verify node, mb==0 stream (with genesis bytes!), and mb==1 stream (cleared genesis) all synced cleanly.
	gotNode, err := dstStore.GetNode(ctx, nodeAddr)
	require.NoError(t, err)
	require.Equal(t, "https://river1.pruned.test", gotNode.Url)

	gotA, _, genBytesA, err := dstStore.GetStreamWithGenesis(ctx, sidA, 0, true)
	require.NoError(t, err)
	require.Equal(t, uint64(0), gotA.LastMiniblockNum)
	require.Equal(t, []byte("genesis-A-bytes"), genBytesA)

	gotB, gotGenHashB, genBytesB, err := dstStore.GetStreamWithGenesis(ctx, sidB, 0, true)
	require.NoError(t, err)
	require.Equal(t, uint64(1), gotB.LastMiniblockNum)
	require.Equal(t, mb1B, common.Hash(gotB.LastMiniblockHash))
	require.Equal(
		t,
		genB,
		common.Hash(gotGenHashB),
		"follower must preserve true genesis_miniblock_hash even after mb advances past 0",
	)
	require.Empty(t, genBytesB)

	// Strengthened VerifyParity (including raw eth_call ABI byte-diff & NOT_FOUND revert) must pass against pruning
	// proxy.
	require.NoError(t, VerifyParity(ctx, dstStore, abis, VerifyOptions{
		RPCURL:       pruningProxy.URL,
		RegistryAddr: regAddr,
		SampleSize:   10,
		Pinned:       false,
	}, nil))
	// A failed replacement must restore even the old head and reverse indexes.
	_, err = dstStore.pool.Exec(ctx, "ALTER TABLE streams ADD CONSTRAINT simulate_failure CHECK (idx < 0) NOT VALID")
	require.NoError(t, err)
	options := ExportOptions{RPCURL: srcHTTP.URL, RegistryAddr: regAddr, Pinned: true}
	_, err = ExportSnapshot(ctx, dstStore, abis, options, nil)
	require.ErrorContains(t, err, "simulate_failure")
	count, err := dstStore.GetStreamCountOnNode(ctx, nodeAddr, 0, true)
	require.NoError(t, err)
	require.Equal(t, uint64(2), count)
	_, err = dstStore.pool.Exec(ctx, "ALTER TABLE streams DROP CONSTRAINT simulate_failure")
	require.NoError(t, err)
	options.MaxStreams = 1
	_, err = ExportSnapshot(ctx, dstStore, abis, options, nil)
	require.NoError(t, err)
	_, err = dstStore.PromoteAuthoritative(ctx, 1000)
	require.ErrorContains(t, err, "incomplete")
	// Reproduce adjacent and separated duplicates from upstream contract arrays.
	other := common.HexToAddress("0x42")
	fixtures := []struct {
		id    [32]byte
		nodes []common.Address
	}{
		{sidA, []common.Address{nodeAddr, nodeAddr, other}},
		{sidB, []common.Address{nodeAddr, other, nodeAddr}},
	}
	for _, f := range fixtures {
		_, err = srcStore.pool.Exec(ctx, "UPDATE streams SET nodes=$1 WHERE stream_id=$2", encodeAddresses(f.nodes), f.id[:])
		require.NoError(t, err)
	}
	options.MaxStreams = 0
	_, err = ExportSnapshot(ctx, dstStore, abis, options, nil)
	require.NoError(t, err)
	for i, f := range fixtures {
		got, err := dstStore.GetStream(ctx, f.id, 0, true)
		require.NoError(t, err)
		require.Equal(t, f.nodes, got.Nodes)
		for _, addr := range []common.Address{nodeAddr, other} {
			var idx int64
			require.NoError(t, dstStore.pool.QueryRow(ctx, "SELECT idx FROM stream_nodes WHERE node_address=$1 AND stream_id=$2", addr.Bytes(), f.id[:]).Scan(&idx))
			require.Equal(t, int64(i), idx)
		}
	}
	first, err := dstStore.PromoteAuthoritative(ctx, 1000)
	require.NoError(t, err)
	second, err := dstStore.PromoteAuthoritative(ctx, 1000)
	require.NoError(t, err)
	require.Equal(t, first, second)
}

func TestUnknownMethodsShareMetricLabel(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := NewServer(nil, nil, nil, NewMetrics(reg))
	for i := range 100 {
		resp := s.dispatchOne(context.Background(), rpcRequest{Method: big.NewInt(int64(i)).String()}, true, "public")
		require.Equal(t, -32601, resp.Error.Code)
	}
	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 3)
	for _, family := range families {
		require.Len(t, family.Metric, 1)
	}
}

func mustReadAll(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	var buf bytes.Buffer
	_, err := buf.ReadFrom(resp.Body)
	require.NoError(t, err)
	return buf.Bytes()
}

// Readers crossing a block boundary must observe the entire old row followed by
// the entire new row, even when there are multiple updates in one open block.
func TestConcurrentStreamSnapshots(t *testing.T) {
	ctx := context.Background()
	store, _, pool := openTestStore(t)
	require.NoError(t, store.EnsureMeta(ctx, 550, common.Address{1}, common.Address{2}, 100, true))
	id := [32]byte{0x20, 1}
	_, err := pool.Exec(
		ctx,
		`INSERT INTO streams VALUES (0, $1, $1, 0, 1, 0, ARRAY[$2::bytea], $1, $2, 100, 100)`,
		id[:],
		[]byte{1},
	)
	require.NoError(t, err)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `UPDATE streams SET last_miniblock_num=1, genesis_miniblock=NULL, updated_block=101;
 UPDATE streams SET last_miniblock_num=2, flags=1, updated_block=101`)
	require.NoError(t, err)
	observed := make(chan error, 1)
	go func() {
		for range 50 {
			st, _, gen, e := store.GetStreamWithGenesis(ctx, id, 100, false)
			if e != nil {
				observed <- e
				return
			}
			if st.LastMiniblockNum != 0 || st.Flags != 0 || !bytes.Equal(gen, []byte{1}) {
				observed <- ethereum.NotFound
				return
			}
		}
		observed <- nil
	}()
	require.NoError(t, tx.Commit(ctx))
	_, _, err = store.SealNextBlock(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, <-observed)
	st, _, gen, err := store.GetStreamWithGenesis(ctx, id, 0, true)
	require.NoError(t, err)
	require.Equal(t, uint64(2), st.LastMiniblockNum)
	require.Equal(t, uint64(1), st.Flags)
	require.Empty(t, gen)
}
