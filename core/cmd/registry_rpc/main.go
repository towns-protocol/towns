package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/towns-protocol/towns/core/registry_rpc"
)

const (
	defaultChainID      = uint64(550)
	defaultRegistryAddr = "0x1298c03Fde548dc433a452573E36A713b38A0404"
	defaultOwnerAddr    = "0x63217D4c321CC02Ed306cB3843309184D347667B"
)

func validateUpstreamRPC(rawURL string, allowPublic bool) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return errors.New("missing required --upstream-rpc (or UPSTREAM_RIVER_RPC_URL): pass a direct Caldera RPC URL")
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid --upstream-rpc %q", rawURL)
	}
	host := strings.ToLower(u.Hostname())
	if !allowPublic && (host == "mainnet.rpc.towns.com" || host == "mainnet.rpc.river.build") {
		return fmt.Errorf(
			"refusing public hostname %q as --upstream-rpc (risk of self-loop after DNS cutover); use a direct Caldera URL or pass --allow-public-upstream",
			host,
		)
	}
	return nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	logger, _ := zap.NewProduction()
	defer func() { _ = logger.Sync() }()
	log := logger.Sugar()

	var (
		dbURL        string
		chainID      uint64
		registryAddr string
		ownerAddr    string
	)

	rootCmd := &cobra.Command{
		Use:   "registry-rpc",
		Short: "Postgres-backed RiverRegistry EVM JSON-RPC server and chain 550 state exporter",
	}
	rootCmd.PersistentFlags().StringVar(&dbURL, "db-url", envOr("DATABASE_URL", ""), "Postgres connection URL")
	rootCmd.PersistentFlags().Uint64Var(&chainID, "chain-id", defaultChainID, "EVM chain ID (550 for omega)")
	rootCmd.PersistentFlags().
		StringVar(&registryAddr, "registry-address", envOr("RIVER_REGISTRY_ADDRESS", defaultRegistryAddr), "RiverRegistry contract address")
	rootCmd.PersistentFlags().
		StringVar(&ownerAddr, "owner-address", envOr("RIVER_OWNER_ADDRESS", defaultOwnerAddr), "Owner address for initial bootstrap")

	// --- serve ---
	var (
		internalAddr    string
		publicAddr      string
		blockInterval   time.Duration
		retentionBlocks uint64
		cacheTTL        time.Duration
		initWriteMode   bool
		initBlockNum    uint64
	)
	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the split internal (R/W) and public (R/O) JSON-RPC servers",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			store, abis, pool, err := openStore(ctx, dbURL)
			if err != nil {
				return err
			}
			defer pool.Close()

			if err := store.InitSchema(ctx); err != nil {
				return fmt.Errorf("init schema: %w", err)
			}
			if err := store.EnsureMeta(ctx, chainID, common.HexToAddress(registryAddr), common.HexToAddress(ownerAddr), initBlockNum, initWriteMode); err != nil {
				return fmt.Errorf("ensure meta: %w", err)
			}

			promReg := prometheus.NewRegistry()
			metrics := registry_rpc.NewMetrics(promReg)
			srv := registry_rpc.NewServer(store, abis, log, metrics)
			srv.SetCacheTTL(cacheTTL)

			// Bound public connections separately so slow readers cannot exhaust the write pool.
			publicCfg := pool.Config()
			publicCfg.MaxConns = min(publicCfg.MaxConns, 8)
			publicCfg.MinConns = 0
			publicCfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
			publicPool, err := pgxpool.NewWithConfig(ctx, publicCfg)
			if err != nil {
				return err
			}
			defer publicPool.Close()
			publicHandler := srv.PublicHandlerWithStore(registry_rpc.NewStore(publicPool, abis))

			// Background synthetic block sealer (advisory-locked across replicas; ticks every blockInterval)
			if blockInterval > 0 {
				go func() {
					pollEvery := min(blockInterval/2, 500*time.Millisecond)
					if pollEvery < 10*time.Millisecond {
						pollEvery = 10 * time.Millisecond
					}
					ticker := time.NewTicker(pollEvery)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
							sealed, num, err := store.SealNextBlock(ctx, blockInterval)
							if err != nil && ctx.Err() == nil {
								log.Warnw("Block seal error", "error", err)
							} else if sealed {
								metrics.HeadBlockGauge.Set(float64(num))
							}
						}
					}
				}()
			}

			// Background history pruner
			if retentionBlocks > 0 {
				go func() {
					ticker := time.NewTicker(10 * time.Minute)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
							if err := store.PruneOldHistory(ctx, retentionBlocks); err != nil && ctx.Err() == nil {
								log.Warnw("History prune error", "error", err)
							}
						}
					}
				}()
			}

			intHTTP := &http.Server{
				Addr:              internalAddr,
				Handler:           srv.InternalHandler(promReg),
				ReadHeaderTimeout: 10 * time.Second,
				WriteTimeout:      30 * time.Second,
				IdleTimeout:       120 * time.Second,
			}
			pubHTTP := &http.Server{
				Addr:              publicAddr,
				Handler:           publicHandler,
				ReadHeaderTimeout: 10 * time.Second,
				WriteTimeout:      30 * time.Second,
				IdleTimeout:       120 * time.Second,
			}

			errCh := make(chan error, 2)
			go func() {
				log.Infow("Starting internal R/W JSON-RPC listener", "addr", internalAddr)
				if err := intHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					errCh <- fmt.Errorf("internal listener: %w", err)
				}
			}()
			go func() {
				log.Infow("Starting public R/O JSON-RPC listener", "addr", publicAddr)
				if err := pubHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					errCh <- fmt.Errorf("public listener: %w", err)
				}
			}()

			select {
			case <-ctx.Done():
				log.Infow("Shutting down servers")
			case err := <-errCh:
				return err
			}

			shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = intHTTP.Shutdown(shutCtx)
			_ = pubHTTP.Shutdown(shutCtx)
			return nil
		},
	}
	serveCmd.Flags().
		StringVar(&internalAddr, "internal-addr", envOr("INTERNAL_LISTEN_ADDR", ":8545"), "Internal R/W listen address")
	serveCmd.Flags().
		StringVar(&publicAddr, "public-addr", envOr("PUBLIC_LISTEN_ADDR", ":8546"), "Public R/O listen address")
	serveCmd.Flags().
		DurationVar(&blockInterval, "block-interval", 2*time.Second, "Synthetic block tick interval when idle")
	serveCmd.Flags().
		Uint64Var(&retentionBlocks, "retention-blocks", 302400, "Blocks of event_logs/receipts to retain (~7d at 2s)")
	serveCmd.Flags().
		DurationVar(&cacheTTL, "cache-ttl", 2*time.Second, "Short in-process TTL cache duration for meta and public getAllNodes reads (0 disables)")
	serveCmd.Flags().
		BoolVar(&initWriteMode, "init-write-enabled", false, "Initial write_enabled if bootstrapping an empty DB")
	serveCmd.Flags().Uint64Var(&initBlockNum, "init-block-num", 1, "Initial block number if bootstrapping an empty DB")

	// --- export ---
	var (
		upstreamRPC           string
		allowPublicUpstream   bool
		pageSize              int64
		workers               int
		maxStreams            int64
		configManagers        string
		exportPinned          bool
		exportForce           bool
		fetchAllGenesisHashes bool
	)
	exportCmd := &cobra.Command{
		Use:   "export",
		Short: "Snapshot all RiverRegistry state from an upstream River Chain RPC into Postgres",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateUpstreamRPC(upstreamRPC, allowPublicUpstream); err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			store, abis, pool, err := openStore(ctx, dbURL)
			if err != nil {
				return err
			}
			defer pool.Close()

			var cms []common.Address
			for _, part := range strings.Split(configManagers, ",") {
				p := strings.TrimSpace(part)
				if p != "" {
					cms = append(cms, common.HexToAddress(p))
				}
			}

			blk, err := registry_rpc.ExportSnapshot(ctx, store, abis, registry_rpc.ExportOptions{
				RPCURL:                upstreamRPC,
				RegistryAddr:          common.HexToAddress(registryAddr),
				PageSize:              pageSize,
				Workers:               workers,
				MaxStreams:            maxStreams,
				ConfigManagers:        cms,
				Pinned:                exportPinned,
				Force:                 exportForce,
				FetchAllGenesisHashes: fetchAllGenesisHashes,
			}, log)
			if err != nil {
				return err
			}
			log.Infow("Export complete", "startBlock", blk)
			return nil
		},
	}
	exportCmd.Flags().
		StringVar(&upstreamRPC, "upstream-rpc", envOr("UPSTREAM_RIVER_RPC_URL", ""), "Direct upstream Caldera River Chain RPC URL (required)")
	exportCmd.Flags().
		BoolVar(&allowPublicUpstream, "allow-public-upstream", false, "Allow mainnet.rpc.towns.com/mainnet.rpc.river.build as upstream (only safe before DNS cutover)")
	exportCmd.Flags().Int64Var(&pageSize, "page-size", 500, "Streams per getPaginatedStreams page")
	exportCmd.Flags().IntVar(&workers, "workers", 16, "Concurrent page readers")
	exportCmd.Flags().Int64Var(&maxStreams, "max-streams", 0, "Optional limit on streams exported (0 = all)")
	exportCmd.Flags().
		StringVar(&configManagers, "config-managers", "", "Comma-separated extra addresses to check with isConfigurationManager")
	exportCmd.Flags().
		BoolVar(&exportPinned, "pinned", false, "Pin reads to start block (requires archive node); default false reads latest capped at totalStreams")
	exportCmd.Flags().
		BoolVar(&exportForce, "force", false, "Allow truncating an authoritative DB where write_enabled=true")
	exportCmd.Flags().
		BoolVar(&fetchAllGenesisHashes, "fetch-all-genesis-hashes", false, "Also fetch genesis_miniblock_hash for mb>0 streams (slower; default stores 0x0 for mb>0)")

	// --- follow ---
	var (
		confirmations     uint64
		followOnce        bool
		followUpstreamRPC string
		followAllowPublic bool
	)
	followCmd := &cobra.Command{
		Use:   "follow",
		Short: "Incrementally sync RiverRegistry logs from upstream River Chain into Postgres",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateUpstreamRPC(followUpstreamRPC, followAllowPublic); err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			store, abis, pool, err := openStore(ctx, dbURL)
			if err != nil {
				return err
			}
			defer pool.Close()
			blk, err := registry_rpc.FollowLogs(
				ctx,
				store,
				abis,
				followUpstreamRPC,
				common.HexToAddress(registryAddr),
				followOnce,
				confirmations,
				log,
			)
			if err != nil {
				return err
			}
			log.Infow("Follow synced", "block", blk)
			return nil
		},
	}
	followCmd.Flags().
		StringVar(&followUpstreamRPC, "upstream-rpc", envOr("UPSTREAM_RIVER_RPC_URL", ""), "Direct upstream Caldera River Chain RPC URL (required)")
	followCmd.Flags().
		BoolVar(&followAllowPublic, "allow-public-upstream", false, "Allow mainnet.rpc.towns.com/mainnet.rpc.river.build as upstream (only safe before DNS cutover)")
	followCmd.Flags().Uint64Var(&confirmations, "confirmations", 0, "Leave this many upstream blocks unprocessed at the tip")
	followCmd.Flags().BoolVar(&followOnce, "once", true, "Exit after catching up to the confirmed head")

	// --- verify ---
	var (
		sampleSize        int
		verifyPinned      bool
		verifyUpstreamRPC string
		verifyAllowPublic bool
	)
	verifyCmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify parity between Postgres registry and upstream River Chain",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateUpstreamRPC(verifyUpstreamRPC, verifyAllowPublic); err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			store, abis, pool, err := openStore(ctx, dbURL)
			if err != nil {
				return err
			}
			defer pool.Close()
			return registry_rpc.VerifyParity(ctx, store, abis, registry_rpc.VerifyOptions{
				RPCURL:       verifyUpstreamRPC,
				RegistryAddr: common.HexToAddress(registryAddr),
				SampleSize:   sampleSize,
				Pinned:       verifyPinned,
			}, log)
		},
	}
	verifyCmd.Flags().
		StringVar(&verifyUpstreamRPC, "upstream-rpc", envOr("UPSTREAM_RIVER_RPC_URL", ""), "Direct upstream Caldera River Chain RPC URL (required)")
	verifyCmd.Flags().
		BoolVar(&verifyAllowPublic, "allow-public-upstream", false, "Allow mainnet.rpc.towns.com/mainnet.rpc.river.build as upstream (only safe before DNS cutover)")
	verifyCmd.Flags().IntVar(&sampleSize, "sample-size", 100, "Random streams to cross-check against upstream chain")
	verifyCmd.Flags().
		BoolVar(&verifyPinned, "pinned", false, "Pin upstream reads to LastSyncedBlock (requires archive node); default false reads latest")

	// --- promote ---
	var blockOffset uint64
	promoteCmd := &cobra.Command{
		Use:   "promote",
		Short: "Switch Postgres registry from shadow mode to authoritative write mode",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			store, _, pool, err := openStore(ctx, dbURL)
			if err != nil {
				return err
			}
			defer pool.Close()
			newHead, err := store.PromoteAuthoritative(ctx, blockOffset)
			if err != nil {
				return err
			}
			log.Infow("Promoted registry to authoritative write mode", "newHeadBlock", newHead)
			return nil
		},
	}
	promoteCmd.Flags().Uint64Var(&blockOffset, "block-offset", 1000, "Block number jump above last synced block")

	rootCmd.AddCommand(serveCmd, exportCmd, followCmd, verifyCmd, promoteCmd)
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func openStore(
	ctx context.Context,
	dbURL string,
) (*registry_rpc.Store, *registry_rpc.ContractABIs, *pgxpool.Pool, error) {
	if dbURL == "" {
		return nil, nil, nil, errors.New("missing --db-url or DATABASE_URL")
	}
	abis, err := registry_rpc.LoadContractABIs()
	if err != nil {
		return nil, nil, nil, err
	}
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return nil, nil, nil, err
	}
	if cfg.MaxConns == 0 || cfg.MaxConns > 40 {
		cfg.MaxConns = 40
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, nil, nil, fmt.Errorf("postgres ping: %w", err)
	}
	return registry_rpc.NewStore(pool, abis), abis, pool, nil
}
