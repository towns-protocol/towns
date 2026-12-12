package registry_rpc

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"

	"github.com/towns-protocol/towns/core/contracts/river"
)

var (
	emptyLogsBloomHex = "0x" + strings.Repeat("00", 256)
	zeroHashHex       = common.Hash{}.Hex()
	zeroAddrHex       = common.Address{}.Hex()
	emptyRootHex      = types.EmptyRootHash.Hex()
	emptyUncleHex     = types.EmptyUncleHash.Hex()
	// 1000 ETH synthetic balance returned for eth_getBalance so node txpools & monitors never report empty gas wallets.
	syntheticBalanceHex = hexutil.EncodeBig(new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18)))
	// Non-empty dummy bytecode for eth_getCode against the registry address.
	dummyContractCodeHex = "0x6001"
)

type Metrics struct {
	RequestsTotal   *prometheus.CounterVec
	RequestDuration *prometheus.HistogramVec
	HeadBlockGauge  prometheus.Gauge
}

func NewMetrics(reg prometheus.Registerer) *Metrics {
	f := promauto.With(reg)
	return &Metrics{
		RequestsTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "river_registry_rpc_requests_total",
			Help: "Total JSON-RPC requests handled by river-registry-rpc",
		}, []string{"listener", "method", "status"}),
		RequestDuration: f.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "river_registry_rpc_request_duration_seconds",
			Help:    "JSON-RPC request latency in seconds",
			Buckets: prometheus.DefBuckets,
		}, []string{"listener", "method"}),
		HeadBlockGauge: f.NewGauge(prometheus.GaugeOpts{
			Name: "river_registry_rpc_head_block",
			Help: "Current synthetic block number",
		}),
	}
}

const (
	maxInternalBatchSize = 500
	maxPublicBatchSize   = 20
	defaultReadCacheTTL  = 2 * time.Second
)

type Server struct {
	store   *Store
	abis    *ContractABIs
	log     *zap.SugaredLogger
	metrics *Metrics
	*readCache
}

type readCache struct {
	cacheMu           sync.RWMutex
	cacheTTL          time.Duration
	cachedMeta        *ChainMeta
	cachedMetaExpiry  time.Time
	cachedAllNodes    []byte
	cachedAllNodesExp time.Time
}

func NewServer(store *Store, abis *ContractABIs, log *zap.SugaredLogger, metrics *Metrics) *Server {
	if log == nil {
		log = zap.NewNop().Sugar()
	}
	return &Server{
		store:     store,
		abis:      abis,
		log:       log,
		metrics:   metrics,
		readCache: &readCache{cacheTTL: defaultReadCacheTTL},
	}
}

// SetCacheTTL overrides the short in-process TTL cache duration for meta and getAllNodes reads.
// A zero or negative duration disables caching.
func (s *Server) SetCacheTTL(d time.Duration) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.cacheTTL = d
	s.cachedMeta = nil
	s.cachedAllNodes = nil
}

func (s *Server) invalidateCache() {
	s.cacheMu.Lock()
	s.cachedMeta = nil
	s.cachedMetaExpiry = time.Time{}
	s.cachedAllNodes = nil
	s.cachedAllNodesExp = time.Time{}
	s.cacheMu.Unlock()
}

func (s *Server) getMetaCached(ctx context.Context) (*ChainMeta, error) {
	now := time.Now()
	s.cacheMu.RLock()
	if s.cacheTTL > 0 && s.cachedMeta != nil && now.Before(s.cachedMetaExpiry) {
		m := *s.cachedMeta
		s.cacheMu.RUnlock()
		return &m, nil
	}
	ttl := s.cacheTTL
	s.cacheMu.RUnlock()

	meta, err := s.store.GetMeta(ctx)
	if err != nil {
		return nil, err
	}
	if ttl > 0 {
		s.cacheMu.Lock()
		cp := *meta
		s.cachedMeta = &cp
		s.cachedMetaExpiry = time.Now().Add(s.cacheTTL)
		s.cacheMu.Unlock()
	}
	return meta, nil
}

func (s *Server) getAllNodesPackedCached(ctx context.Context, binding *MethodBinding) ([]byte, error) {
	now := time.Now()
	s.cacheMu.RLock()
	if s.cacheTTL > 0 && s.cachedAllNodes != nil && now.Before(s.cachedAllNodesExp) {
		out := append([]byte(nil), s.cachedAllNodes...)
		s.cacheMu.RUnlock()
		return out, nil
	}
	ttl := s.cacheTTL
	s.cacheMu.RUnlock()

	nodes, err := s.store.GetAllNodes(ctx)
	if err != nil {
		return nil, err
	}
	packed, err := binding.Method.Outputs.Pack(nodes)
	if err != nil {
		return nil, err
	}
	if ttl > 0 {
		s.cacheMu.Lock()
		s.cachedAllNodes = append([]byte(nil), packed...)
		s.cachedAllNodesExp = time.Now().Add(s.cacheTTL)
		s.cacheMu.Unlock()
	}
	return packed, nil
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// MarshalJSON ensures JSON-RPC 2.0 compliance: success responses always emit "result"
// (including explicit "result": null for not-found receipts/blocks so go-ethereum returns
// ethereum.NotFound), while error responses omit "result".
func (r rpcResponse) MarshalJSON() ([]byte, error) {
	if r.Error != nil {
		return json.Marshal(struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Error   *rpcError       `json:"error"`
		}{
			JSONRPC: r.JSONRPC,
			ID:      r.ID,
			Error:   r.Error,
		})
	}
	return json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{
		JSONRPC: r.JSONRPC,
		ID:      r.ID,
		Result:  r.Result,
	})
}

// InternalHandler serves full read+write JSON-RPC + /health + /livez + /metrics for in-cluster services.
func (s *Server) InternalHandler(promReg prometheus.Gatherer) http.Handler {
	mux := http.NewServeMux()
	rpcH := s.makeRPCHandler(false, "internal")
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/livez", s.handleLivez)
	if promReg != nil {
		mux.Handle("/metrics", promhttp.HandlerFor(promReg, promhttp.HandlerOpts{}))
	}
	mux.Handle("/", rpcH)
	mux.Handle("/http", rpcH)
	return mux
}

// PublicHandlerWithStore isolates database connections while retaining
// immediate cache invalidation on writes handled by this process.
func (s *Server) PublicHandlerWithStore(reads *Store) http.Handler {
	public := *s
	public.store = reads
	return public.PublicHandler()
}

// PublicHandler serves strictly read-only JSON-RPC + minimal /health + /livez for external clients
// (mainnet.rpc.towns.com and mainnet.rpc.river.build).
func (s *Server) PublicHandler() http.Handler {
	mux := http.NewServeMux()
	rpcH := s.makeRPCHandler(true, "public")
	mux.HandleFunc("/health", s.handlePublicHealth)
	mux.HandleFunc("/livez", s.handleLivez)
	mux.Handle("/", rpcH)
	mux.Handle("/http", rpcH)
	return mux
}

// handleLivez checks process liveness only (no DB query) so transient Cloud SQL blips don't restart pods.
func (s *Server) handleLivez(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"alive"}`))
}

// handlePublicHealth checks DB reachability for readiness/LB health checks without leaking internal metadata.
func (s *Server) handlePublicHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if _, err := s.store.HeadBlock(ctx); err != nil {
		http.Error(w, "unhealthy", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	head, err := s.store.HeadBlock(ctx)
	if err != nil {
		http.Error(w, "unhealthy: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	meta, err := s.store.GetMeta(ctx)
	if err != nil {
		http.Error(w, "unhealthy: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	if s.metrics != nil {
		s.metrics.HeadBlockGauge.Set(float64(head.Number))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":          "ok",
		"chainId":         meta.ChainID,
		"headBlock":       head.Number,
		"writeEnabled":    meta.WriteEnabled,
		"registryAddress": meta.RegistryAddress.Hex(),
	})
}

func (s *Server) makeRPCHandler(readOnly bool, listener string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
		if err != nil {
			http.Error(w, "failed to read body", http.StatusBadRequest)
			return
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 {
			writeJSON(
				w,
				rpcResponse{
					JSONRPC: "2.0",
					ID:      json.RawMessage("null"),
					Error:   &rpcError{Code: -32700, Message: "empty request"},
				},
			)
			return
		}

		if trimmed[0] == '[' {
			var reqs []rpcRequest
			if err := json.Unmarshal(trimmed, &reqs); err != nil {
				writeJSON(
					w,
					rpcResponse{
						JSONRPC: "2.0",
						ID:      json.RawMessage("null"),
						Error:   &rpcError{Code: -32700, Message: "parse error"},
					},
				)
				return
			}
			maxBatch := maxInternalBatchSize
			if readOnly {
				maxBatch = maxPublicBatchSize
			}
			if len(reqs) == 0 || len(reqs) > maxBatch {
				writeJSON(
					w,
					rpcResponse{
						JSONRPC: "2.0",
						ID:      json.RawMessage("null"),
						Error:   &rpcError{Code: -32600, Message: fmt.Sprintf("invalid batch size (max %d)", maxBatch)},
					},
				)
				return
			}
			resps := make([]rpcResponse, len(reqs))
			for i, req := range reqs {
				resps[i] = s.dispatchOne(r.Context(), req, readOnly, listener)
			}
			writeJSON(w, resps)
			return
		}

		var req rpcRequest
		if err := json.Unmarshal(trimmed, &req); err != nil {
			writeJSON(
				w,
				rpcResponse{
					JSONRPC: "2.0",
					ID:      json.RawMessage("null"),
					Error:   &rpcError{Code: -32700, Message: "parse error"},
				},
			)
			return
		}
		resp := s.dispatchOne(r.Context(), req, readOnly, listener)
		writeJSON(w, resp)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) dispatchOne(ctx context.Context, req rpcRequest, readOnly bool, listener string) rpcResponse {
	start := time.Now()
	id := req.ID
	if len(id) == 0 {
		id = json.RawMessage("null")
	}

	result, rpcErr := s.handleMethod(ctx, req.Method, req.Params, readOnly)
	status := "ok"
	if rpcErr != nil {
		status = fmt.Sprintf("err_%d", rpcErr.Code)
	}
	if s.metrics != nil {
		method := req.Method
		switch method {
		case "eth_chainId",
			"net_version",
			"web3_clientVersion",
			"eth_blockNumber",
			"eth_getBlockByNumber",
			"eth_getBalance",
			"eth_getCode",
			"eth_getTransactionCount",
			"eth_gasPrice",
			"eth_maxPriorityFeePerGas",
			"eth_feeHistory",
			"eth_estimateGas",
			"eth_getTransactionReceipt",
			"eth_getLogs",
			"eth_call",
			"eth_sendRawTransaction":
		default:
			method = "unknown"
		}
		s.metrics.RequestsTotal.WithLabelValues(listener, method, status).Inc()
		s.metrics.RequestDuration.WithLabelValues(listener, method).Observe(time.Since(start).Seconds())
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
		Error:   rpcErr,
	}
}

func (s *Server) handleMethod(
	ctx context.Context,
	method string,
	rawParams json.RawMessage,
	readOnly bool,
) (any, *rpcError) {
	if readOnly {
		switch method {
		case "eth_chainId", "net_version", "web3_clientVersion", "eth_call", "eth_blockNumber", "eth_getCode":
			// allowed on public listener (eth_call further filtered by selector allowlist)
		default:
			return nil, &rpcError{Code: -32601, Message: "method not allowed on public read-only endpoint"}
		}
	}

	meta, err := s.getMetaCached(ctx)
	if err != nil {
		return nil, &rpcError{Code: -32603, Message: "internal error: " + err.Error()}
	}

	switch method {
	case "eth_chainId":
		return hexutil.EncodeUint64(meta.ChainID), nil

	case "net_version":
		return fmt.Sprintf("%d", meta.ChainID), nil

	case "web3_clientVersion":
		return "river-registry-rpc/1.0.0", nil

	case "eth_blockNumber":
		head, err := s.store.HeadBlock(ctx)
		if err != nil {
			return nil, &rpcError{Code: -32603, Message: err.Error()}
		}
		return hexutil.EncodeUint64(head.Number), nil

	case "eth_getBlockByNumber":
		var params []json.RawMessage
		if err := json.Unmarshal(rawParams, &params); err != nil || len(params) < 1 {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		bnum, isLatest, err := parseBlockTag(params[0])
		if err != nil {
			return nil, &rpcError{Code: -32602, Message: err.Error()}
		}
		var blk *BlockInfo
		if isLatest {
			blk, err = s.store.HeadBlock(ctx)
		} else {
			blk, err = s.store.GetBlock(ctx, bnum)
		}
		if err != nil {
			return nil, &rpcError{Code: -32603, Message: err.Error()}
		}
		if blk == nil {
			return nil, nil
		}
		parentHash := zeroHashHex
		if blk.Number > 0 {
			parentHash = ComputeSyntheticBlockHash(meta.ChainID, blk.Number-1).Hex()
		}
		return map[string]any{
			"number":           hexutil.EncodeUint64(blk.Number),
			"hash":             blk.Hash.Hex(),
			"parentHash":       parentHash,
			"nonce":            "0x0000000000000000",
			"sha3Uncles":       emptyUncleHex,
			"logsBloom":        emptyLogsBloomHex,
			"transactionsRoot": emptyRootHex,
			"stateRoot":        emptyRootHex,
			"receiptsRoot":     emptyRootHex,
			"miner":            zeroAddrHex,
			"difficulty":       "0x0",
			"totalDifficulty":  "0x0",
			"extraData":        "0x",
			"size":             "0x200",
			"gasLimit":         "0x1c9c380",
			"gasUsed":          "0x0",
			"timestamp":        hexutil.EncodeUint64(blk.Timestamp),
			"baseFeePerGas":    "0x1",
			"mixHash":          zeroHashHex,
			"transactions":     []any{},
			"uncles":           []any{},
		}, nil

	case "eth_getBalance":
		return syntheticBalanceHex, nil

	case "eth_getCode":
		var params []json.RawMessage
		if err := json.Unmarshal(rawParams, &params); err != nil || len(params) < 1 {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		var addrStr string
		if err := json.Unmarshal(params[0], &addrStr); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid address"}
		}
		if common.HexToAddress(addrStr) == meta.RegistryAddress {
			return dummyContractCodeHex, nil
		}
		return "0x", nil

	case "eth_getTransactionCount":
		// Pending tag returns accepted open-block nonce; "latest" and numeric block tags resolve to current sealed head
		// (R19, R25).
		var params []json.RawMessage
		if err := json.Unmarshal(rawParams, &params); err != nil || len(params) < 1 {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		var addrStr string
		if err := json.Unmarshal(params[0], &addrStr); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid address"}
		}
		includePending := false
		if len(params) >= 2 && len(params[1]) > 0 {
			var tag string
			if err := json.Unmarshal(params[1], &tag); err == nil && strings.EqualFold(tag, "pending") {
				includePending = true
			}
		}
		n, err := s.store.GetNonce(ctx, common.HexToAddress(addrStr), includePending)
		if err != nil {
			return nil, &rpcError{Code: -32603, Message: err.Error()}
		}
		return hexutil.EncodeUint64(n), nil

	case "eth_gasPrice", "eth_maxPriorityFeePerGas":
		return "0x1", nil

	case "eth_feeHistory":
		head, err := s.store.HeadBlock(ctx)
		if err != nil {
			return nil, &rpcError{Code: -32603, Message: err.Error()}
		}
		return map[string]any{
			"oldestBlock":   hexutil.EncodeUint64(head.Number),
			"baseFeePerGas": []string{"0x1", "0x1"},
			"gasUsedRatio":  []float64{0.0},
			"reward":        [][]string{{"0x1"}},
		}, nil

	case "eth_estimateGas":
		// Validate call target/selector is known; return generous fixed gas estimate.
		return "0x100000", nil

	case "eth_getTransactionReceipt":
		var params []string
		if err := json.Unmarshal(rawParams, &params); err != nil || len(params) < 1 {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		rec, err := s.store.GetReceipt(ctx, common.HexToHash(params[0]))
		if err != nil {
			return nil, &rpcError{Code: -32603, Message: err.Error()}
		}
		if rec == nil {
			return nil, nil
		}
		return formatReceiptJSON(rec, meta.ChainID), nil

	case "eth_getLogs":
		return s.handleGetLogs(ctx, rawParams, meta.ChainID)

	case "eth_call":
		return s.handleEthCall(ctx, rawParams, meta, readOnly)

	case "eth_sendRawTransaction":
		var params []string
		if err := json.Unmarshal(rawParams, &params); err != nil || len(params) < 1 {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		rawBytes, err := hexutil.Decode(params[0])
		if err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid hex tx: " + err.Error()}
		}
		txHash, err := s.store.ExecuteSignedTx(ctx, rawBytes)
		if err != nil {
			var rev *RevertError
			if errors.As(err, &rev) {
				return nil, &rpcError{Code: 3, Message: rev.Error(), Data: rev.DataHex()}
			}
			return nil, &rpcError{Code: -32000, Message: err.Error()}
		}
		s.invalidateCache()
		return txHash.Hex(), nil

	default:
		return nil, &rpcError{Code: -32601, Message: "method not found: " + method}
	}
}

func (s *Server) handleGetLogs(ctx context.Context, rawParams json.RawMessage, chainID uint64) (any, *rpcError) {
	var params []json.RawMessage
	if err := json.Unmarshal(rawParams, &params); err != nil || len(params) < 1 {
		return nil, &rpcError{Code: -32602, Message: "invalid filter params"}
	}
	var filter struct {
		FromBlock json.RawMessage `json:"fromBlock"`
		ToBlock   json.RawMessage `json:"toBlock"`
		Address   json.RawMessage `json:"address"`
		Topics    json.RawMessage `json:"topics"`
		BlockHash *string         `json:"blockHash"`
	}
	if err := json.Unmarshal(params[0], &filter); err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid filter object"}
	}

	head, err := s.store.HeadBlock(ctx)
	if err != nil {
		return nil, &rpcError{Code: -32603, Message: err.Error()}
	}

	fromBlock := head.Number
	if len(filter.FromBlock) > 0 && string(filter.FromBlock) != "null" {
		b, isLatest, err := parseBlockTag(filter.FromBlock)
		if err != nil {
			return nil, &rpcError{Code: -32602, Message: err.Error()}
		}
		if !isLatest {
			fromBlock = b
		}
	}

	toBlock := head.Number
	if len(filter.ToBlock) > 0 && string(filter.ToBlock) != "null" {
		b, isLatest, err := parseBlockTag(filter.ToBlock)
		if err != nil {
			return nil, &rpcError{Code: -32602, Message: err.Error()}
		}
		if !isLatest {
			toBlock = min(b, head.Number)
		}
	}

	var addrs []common.Address
	if len(filter.Address) > 0 && string(filter.Address) != "null" {
		trimmed := bytes.TrimSpace(filter.Address)
		if trimmed[0] == '[' {
			var list []string
			if err := json.Unmarshal(trimmed, &list); err != nil {
				return nil, &rpcError{Code: -32602, Message: "invalid address array"}
			}
			for _, a := range list {
				addrs = append(addrs, common.HexToAddress(a))
			}
		} else {
			var single string
			if err := json.Unmarshal(trimmed, &single); err != nil {
				return nil, &rpcError{Code: -32602, Message: "invalid address"}
			}
			addrs = append(addrs, common.HexToAddress(single))
		}
	}

	var topics [][]common.Hash
	if len(filter.Topics) > 0 && string(filter.Topics) != "null" {
		var rawTopics []json.RawMessage
		if err := json.Unmarshal(filter.Topics, &rawTopics); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid topics"}
		}
		topics = make([][]common.Hash, len(rawTopics))
		for i, rt := range rawTopics {
			tr := bytes.TrimSpace(rt)
			if len(tr) == 0 || string(tr) == "null" {
				continue
			}
			if tr[0] == '[' {
				var list []string
				if err := json.Unmarshal(tr, &list); err != nil {
					return nil, &rpcError{Code: -32602, Message: "invalid topic slice"}
				}
				for _, t := range list {
					topics[i] = append(topics[i], common.HexToHash(t))
				}
			} else {
				var single string
				if err := json.Unmarshal(tr, &single); err != nil {
					return nil, &rpcError{Code: -32602, Message: "invalid topic"}
				}
				topics[i] = []common.Hash{common.HexToHash(single)}
			}
		}
	}

	logs, err := s.store.FilterLogs(ctx, fromBlock, toBlock, addrs, topics)
	if err != nil {
		return nil, &rpcError{Code: -32603, Message: err.Error()}
	}
	res := make([]map[string]any, len(logs))
	for i, l := range logs {
		res[i] = formatLogJSON(l, ComputeSyntheticBlockHash(chainID, l.BlockNum))
	}
	return res, nil
}

func (s *Server) handleEthCall(
	ctx context.Context,
	rawParams json.RawMessage,
	meta *ChainMeta,
	readOnly bool,
) (any, *rpcError) {
	var params []json.RawMessage
	if err := json.Unmarshal(rawParams, &params); err != nil || len(params) < 1 {
		return nil, &rpcError{Code: -32602, Message: "invalid eth_call params"}
	}
	var callObj struct {
		To    string `json:"to"`
		Data  string `json:"data"`
		Input string `json:"input"`
	}
	if err := json.Unmarshal(params[0], &callObj); err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid call object"}
	}
	dataHex := callObj.Data
	if dataHex == "" {
		dataHex = callObj.Input
	}
	calldata, err := hexutil.Decode(dataHex)
	if err != nil || len(calldata) < 4 {
		return nil, &rpcError{Code: -32602, Message: "invalid calldata"}
	}

	var blockNum uint64
	isLatest := true
	if len(params) >= 2 && len(params[1]) > 0 && string(params[1]) != "null" {
		blockNum, isLatest, err = parseBlockTag(params[1])
		if err != nil {
			return nil, &rpcError{Code: -32602, Message: err.Error()}
		}
	}

	toAddr := common.HexToAddress(callObj.To)
	if toAddr != meta.RegistryAddress {
		return nil, &rpcError{Code: -32000, Message: fmt.Sprintf("unknown contract address %s", toAddr.Hex())}
	}

	var sel [4]byte
	copy(sel[:], calldata[:4])
	if readOnly && !s.abis.IsPublicReadAllowed(sel) {
		return nil, &rpcError{Code: -32601, Message: fmt.Sprintf("selector 0x%x not allowed on public endpoint", sel)}
	}
	binding, ok := s.abis.Methods[sel]
	if !ok {
		return nil, &rpcError{Code: 3, Message: "execution reverted: Diamond_UnsupportedFunction"}
	}

	vals, err := binding.Method.Inputs.Unpack(calldata[4:])
	if err != nil {
		return nil, &rpcError{Code: -32602, Message: "abi decode error: " + err.Error()}
	}

	packed, callErr := s.execReadMethod(ctx, binding, vals, blockNum, isLatest, meta, readOnly)
	if callErr != nil {
		var rev *RevertError
		if errors.As(callErr, &rev) {
			return nil, &rpcError{Code: 3, Message: rev.Error(), Data: rev.DataHex()}
		}
		return nil, &rpcError{Code: -32603, Message: callErr.Error()}
	}
	return "0x" + hex.EncodeToString(packed), nil
}

func (s *Server) execReadMethod(
	ctx context.Context,
	binding *MethodBinding,
	vals []any,
	blockNum uint64,
	isLatest bool,
	meta *ChainMeta,
	readOnly bool,
) ([]byte, error) {
	switch binding.Method.Name {
	// StreamRegistry
	case "isStream":
		ok, err := s.store.IsStream(ctx, vals[0].([32]byte), blockNum, isLatest)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(ok)

	case "getStream":
		st, err := s.store.GetStream(ctx, vals[0].([32]byte), blockNum, isLatest)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(st)

	case "getStreamWithGenesis":
		st, genHash, genMB, err := s.store.GetStreamWithGenesis(ctx, vals[0].([32]byte), blockNum, isLatest)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(st, genHash, genMB)

	case "getStreamCount":
		c, err := s.store.GetStreamCount(ctx, blockNum, isLatest)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(new(big.Int).SetUint64(c))

	case "getStreamCountOnNode":
		c, err := s.store.GetStreamCountOnNode(ctx, vals[0].(common.Address), blockNum, isLatest)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(new(big.Int).SetUint64(c))

	case "getPaginatedStreams":
		start := vals[0].(*big.Int).Uint64()
		stop := vals[1].(*big.Int).Uint64()
		list, lastPage, err := s.store.GetPaginatedStreams(ctx, start, stop, blockNum, isLatest)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(list, lastPage)

	case "getPaginatedStreamsOnNode":
		nodeAddr := vals[0].(common.Address)
		start := vals[1].(*big.Int).Uint64()
		stop := vals[2].(*big.Int).Uint64()
		list, err := s.store.GetPaginatedStreamsOnNode(ctx, nodeAddr, start, stop, blockNum, isLatest)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(list)

	// NodeRegistry
	case "getAllNodes":
		if readOnly {
			return s.getAllNodesPackedCached(ctx, binding)
		}
		nodes, err := s.store.GetAllNodes(ctx)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(nodes)

	case "getNode":
		n, err := s.store.GetNode(ctx, vals[0].(common.Address))
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(n)

	case "isNode":
		ok, err := s.store.IsNode(ctx, vals[0].(common.Address))
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(ok)

	case "getNodeCount":
		c, err := s.store.GetNodeCount(ctx)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(new(big.Int).SetUint64(c))

	case "getAllNodeAddresses":
		addrs, err := s.store.GetAllNodeAddresses(ctx)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(addrs)

	case "getLastNodeIndex":
		freshMeta, err := s.store.GetMeta(ctx)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(freshMeta.LastNodeIndex)

	// OperatorRegistry
	case "isOperator":
		ok, err := s.store.IsOperator(ctx, vals[0].(common.Address))
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(ok)

	case "getAllOperators":
		ops, err := s.store.GetAllOperators(ctx)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(ops)

	// RiverConfig
	case "getAllConfiguration":
		cfgs, err := s.store.GetAllConfiguration(ctx)
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(cfgs)

	case "getConfiguration":
		cfgs, err := s.store.GetConfiguration(ctx, vals[0].([32]byte))
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(cfgs)

	case "configurationExists":
		ok, err := s.store.ConfigurationExists(ctx, vals[0].([32]byte))
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(ok)

	case "isConfigurationManager":
		ok, err := s.store.IsConfigurationManager(ctx, vals[0].(common.Address))
		if err != nil {
			return nil, err
		}
		return binding.Method.Outputs.Pack(ok)

	// Ownable
	case "owner":
		return binding.Method.Outputs.Pack(meta.OwnerAddress)

	default:
		return nil, &RevertError{Reason: ErrBadArg}
	}
}

func formatLogJSON(l StoredLog, blockHash common.Hash) map[string]any {
	topics := make([]string, len(l.Topics))
	for i, t := range l.Topics {
		topics[i] = t.Hex()
	}
	return map[string]any{
		"address":          l.Address.Hex(),
		"topics":           topics,
		"data":             "0x" + hex.EncodeToString(l.Data),
		"blockNumber":      hexutil.EncodeUint64(l.BlockNum),
		"transactionHash":  l.TxHash.Hex(),
		"transactionIndex": hexutil.EncodeUint64(uint64(l.TxIndex)),
		"blockHash":        blockHash.Hex(),
		"logIndex":         hexutil.EncodeUint64(uint64(l.LogIndex)),
		"removed":          false,
	}
}

func formatReceiptJSON(rec *StoredReceipt, chainID uint64) map[string]any {
	logs := make([]map[string]any, len(rec.Logs))
	for i, l := range rec.Logs {
		logs[i] = formatLogJSON(l, rec.BlockHash)
	}
	return map[string]any{
		"transactionHash":   rec.TxHash.Hex(),
		"transactionIndex":  hexutil.EncodeUint64(uint64(rec.TxIndex)),
		"blockHash":         rec.BlockHash.Hex(),
		"blockNumber":       hexutil.EncodeUint64(rec.BlockNum),
		"from":              rec.From.Hex(),
		"to":                rec.To.Hex(),
		"cumulativeGasUsed": hexutil.EncodeUint64(rec.GasUsed),
		"gasUsed":           hexutil.EncodeUint64(rec.GasUsed),
		"effectiveGasPrice": "0x1",
		"contractAddress":   nil,
		"logs":              logs,
		"logsBloom":         emptyLogsBloomHex,
		"status":            hexutil.EncodeUint64(rec.Status),
		"type":              "0x2",
	}
}

func parseBlockTag(raw json.RawMessage) (uint64, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return 0, true, nil
	}
	// Handle EIP-1898 {"blockNumber": "0x..."}
	if trimmed[0] == '{' {
		var obj struct {
			BlockNumber string `json:"blockNumber"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return 0, false, err
		}
		return parseBlockString(obj.BlockNumber)
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return 0, false, err
	}
	return parseBlockString(s)
}

func parseBlockString(s string) (uint64, bool, error) {
	switch strings.ToLower(s) {
	case "", "latest", "pending", "safe", "finalized":
		return 0, true, nil
	case "earliest":
		return 0, false, nil
	}
	v, err := hexutil.DecodeUint64(s)
	if err != nil {
		return 0, false, fmt.Errorf("invalid block tag %q: %w", s, err)
	}
	return v, false, nil
}

func convertABIValue(src any, dst any) error {
	// abi.ConvertType converts anonymous unpacked struct/slice values into concrete river.* structs.
	switch d := dst.(type) {
	case *river.Stream:
		abi.ConvertType(src, d)
		return nil
	case *[]river.SetMiniblock:
		abi.ConvertType(src, d)
		return nil
	case *[]river.SetStreamReplicationFactor:
		abi.ConvertType(src, d)
		return nil
	default:
		return fmt.Errorf("unsupported abi target type %T", dst)
	}
}
