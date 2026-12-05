package registry_rpc

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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
	"github.com/towns-protocol/towns/core/contracts/river"
)

func sendContractTx(
	t *testing.T,
	ctx context.Context,
	client *ethclient.Client,
	chainID uint64,
	key *ecdsa.PrivateKey,
	to common.Address,
	data []byte,
) *types.Receipt {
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

	receipt, err := client.TransactionReceipt(ctx, signed.Hash())
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.Equal(t, uint64(1), receipt.Status)
	return receipt
}

func TestRegistryRPC_EndToEnd(t *testing.T) {
	dbURL := os.Getenv("TEST_REGISTRY_DB_URL")
	if dbURL == "" {
		t.Skip("set TEST_REGISTRY_DB_URL to run Postgres integration test")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	require.NoError(t, err)
	defer pool.Close()

	abis, err := LoadContractABIs()
	require.NoError(t, err)

	store := NewStore(pool, abis)
	require.NoError(t, store.InitSchema(ctx))

	// Clean tables for deterministic test run.
	_, err = pool.Exec(ctx, `
		TRUNCATE TABLE stream_nodes, stream_placement_history, streams, nodes, operators, config_managers, config_settings, event_logs, tx_receipts, nonces, blocks, chain_meta
	`)
	require.NoError(t, err)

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

	pubServer := httptest.NewServer(srv.PublicHandler())
	defer pubServer.Close()

	intClient, err := ethclient.DialContext(ctx, intServer.URL)
	require.NoError(t, err)
	defer intClient.Close()

	pubClient, err := ethclient.DialContext(ctx, pubServer.URL+"/http")
	require.NoError(t, err)
	defer pubClient.Close()

	// 1. ChainID, HeaderByNumber, Balance
	gotChainID, err := intClient.ChainID(ctx)
	require.NoError(t, err)
	require.Equal(t, chainID, gotChainID.Uint64())

	pubChainID, err := pubClient.ChainID(ctx)
	require.NoError(t, err)
	require.Equal(t, chainID, pubChainID.Uint64())

	hdr, err := intClient.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(40_165_000), hdr.Number.Uint64())

	bal, err := intClient.BalanceAt(ctx, node1Addr, nil)
	require.NoError(t, err)
	require.True(t, bal.Sign() > 0)

	// 2. Owner approves operator & config manager; operator registers 2 nodes
	data, err := abis.OperatorABI.Pack("approveOperator", opAddr)
	require.NoError(t, err)
	sendContractTx(t, ctx, intClient, chainID, ownerKey, regAddr, data)

	data, err = abis.ConfigABI.Pack("approveConfigurationManager", ownerAddr)
	require.NoError(t, err)
	sendContractTx(t, ctx, intClient, chainID, ownerKey, regAddr, data)

	data, err = abis.NodeABI.Pack("registerNode", node1Addr, "https://river1.nodes.omega.towns.com", river.NodeStatus_Operational)
	require.NoError(t, err)
	sendContractTx(t, ctx, intClient, chainID, opKey, regAddr, data)

	data, err = abis.NodeABI.Pack("registerNode", node2Addr, "https://river2.nodes.omega.towns.com", river.NodeStatus_Operational)
	require.NoError(t, err)
	sendContractTx(t, ctx, intClient, chainID, opKey, regAddr, data)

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
	sendContractTx(t, ctx, intClient, chainID, ownerKey, regAddr, data)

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
	recAlloc1 := sendContractTx(t, ctx, intClient, chainID, node1Key, regAddr, data)
	require.Len(t, recAlloc1.Logs, 1)

	sid2 := [32]byte{0xa1, 0x02}
	genHash2 := crypto.Keccak256Hash([]byte("genesis-2"))
	data = river.StreamRegistry.PackAllocateStream(sid2, []common.Address{node1Addr}, genHash2, []byte("genesis-2"))
	sendContractTx(t, ctx, intClient, chainID, node1Key, regAddr, data)

	// Verify GetStreamWithGenesis returns genesis bytes before mb 1
	st1, gh1, gb1, err := streamRegPub.GetStreamWithGenesis(ctx, sid1, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(0), st1.LastMiniblockNum)
	require.Equal(t, genHash1, gh1)
	require.Equal(t, genBytes1, gb1)

	// 5. SetStreamLastMiniblockBatch: 1 valid (0->1) + 1 invalid BAD_ARG (wrong prev hash)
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
	recBatch := sendContractTx(t, ctx, intClient, chainID, node1Key, regAddr, data)
	require.Len(t, recBatch.Logs, 2) // 1 StreamLastMiniblockUpdateFailed + 1 StreamUpdated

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

	// Verify genesis bytes were cleared on 0->1 transition
	st1After, _, gb1After, err := streamRegPub.GetStreamWithGenesis(ctx, sid1, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(1), st1After.LastMiniblockNum)
	require.Equal(t, mb1Hash, common.Hash(st1After.LastMiniblockHash))
	require.Empty(t, gb1After)

	// 6. Placement update (setStreamReplicationFactor) + swap-and-pop + blockNum-1 history diff
	data = river.StreamRegistry.PackSetStreamReplicationFactor([]river.SetStreamReplicationFactor{
		{
			StreamId:          sid1,
			Nodes:             []common.Address{node2Addr},
			ReplicationFactor: 1,
		},
	})
	recPlace := sendContractTx(t, ctx, intClient, chainID, ownerKey, regAddr, data)
	placeBlock := recPlace.BlockNumber.Uint64()

	// Historical GetStreamOnBlock(sid1, placeBlock-1) must return OLD node [node1Addr]
	oldSt, err := streamRegInt.GetStreamOnBlock(ctx, sid1, blockchain.BlockNumber(placeBlock-1))
	require.NoError(t, err)
	require.Equal(t, []common.Address{node1Addr}, oldSt.Nodes)

	// Latest GetStream must return NEW node [node2Addr]
	newSt, err := streamRegInt.GetStreamOnLatestBlock(ctx, sid1)
	require.NoError(t, err)
	require.Equal(t, []common.Address{node2Addr}, newSt.Nodes)

	// Verify dense pagination on node1 (only sid2 left at idx 0!) and node2 (sid1 at idx 0!)
	n1Streams, err := streamRegInt.GetPaginatedStreamsOnNode(ctx, 0, node1Addr, 0, 10)
	require.NoError(t, err)
	require.Len(t, n1Streams, 1)
	require.Equal(t, sid2, n1Streams[0].Id)

	n2Streams, err := streamRegInt.GetPaginatedStreamsOnNode(ctx, 0, node2Addr, 0, 10)
	require.NoError(t, err)
	require.Len(t, n2Streams, 1)
	require.Equal(t, sid1, n2Streams[0].Id)

	// 7. FilterLogs returns all emitted events cleanly
	logs, err := intClient.FilterLogs(ctx, ethereum.FilterQuery{
		FromBlock: big.NewInt(40_165_001),
		ToBlock:   new(big.Int).SetUint64(placeBlock),
		Addresses: []common.Address{regAddr},
		Topics:    [][]common.Hash{{abis.TopicStreamUpdated}},
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(logs), 4)

	// 8. Public listener MUST reject writes and internal-only selectors
	rawReq := `{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0x00"]}`
	resp, err := http.Post(pubServer.URL, "application/json", bytes.NewBufferString(rawReq))
	require.NoError(t, err)
	defer resp.Body.Close()
	var parsedResp rpcResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&parsedResp))
	require.NotNil(t, parsedResp.Error)
	require.Equal(t, -32601, parsedResp.Error.Code)

	// 9. Synthetic block ticker advances block when idle
	time.Sleep(20 * time.Millisecond)
	ticked, newHead, err := store.TickBlockIfIdle(ctx, 5*time.Millisecond)
	require.NoError(t, err)
	require.True(t, ticked)
	require.Equal(t, placeBlock+1, newHead)
}
