package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/AndriyZaec/orbital-markets/apps/api/internal/analytics"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/api"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/db"
	liveexecutor "github.com/AndriyZaec/orbital-markets/apps/api/internal/executor"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/liquidity"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/paper"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/scanner"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/venue/aster"
	asteraccount "github.com/AndriyZaec/orbital-markets/apps/api/internal/venue/aster/account"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/venue/aster/bracketcache"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/venue/aster/dataagent"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/venue/hyperliquid"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/venue/pacifica"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/venue/phoenix"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/venue/phoenix/delegation"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	env := os.Getenv("ENV")
	prod := env == "production"

	jwtSecret := os.Getenv("JWT_SECRET")
	if prod && jwtSecret == "" {
		logger.Error("JWT_SECRET required when ENV=production")
		os.Exit(1)
	}

	defaultDB := "orbital.db"
	if prod {
		defaultDB = "/data/orbital.db" // Fly volume mount
	}
	dbPath := envOr("DB_PATH", defaultDB)
	databaseHandles, err := db.OpenHandles(dbPath)
	if err != nil {
		logger.Error("failed to open database", "err", err)
		os.Exit(1)
	}
	defer databaseHandles.Close()
	database := databaseHandles.Writer
	operationalDatabase := databaseHandles.Operational
	analyticsDatabase := databaseHandles.Analytics
	logger.Info("database ready", "path", dbPath)

	pac := pacifica.New(logger)
	hl := hyperliquid.New(logger)
	ast := aster.New(logger)
	phx := phoenix.New(logger)

	sc := scanner.New(logger, pac, hl, ast, phx)

	// Snapshot recorder + retention janitor + rollup aggregator
	recorder := db.NewRecorder(database, sc, logger)
	janitor := db.NewJanitor(database, dbPath, logger)
	rollup := db.NewRollup(database, analyticsDatabase, logger)

	// Paper trading (SQLite-backed)
	store := paper.NewDBStore(database, analyticsDatabase)
	if err := store.LoadFromDB(context.Background()); err != nil {
		logger.Error("failed to load positions from DB", "err", err)
	}
	executor := paper.NewExecutor(logger, store, sc)
	monitor := paper.NewMonitor(logger, executor, store, sc)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	phoenixInfrastructure := startPhoenixInfrastructure(ctx, logger)
	if phoenixInfrastructure != nil {
		defer phoenixInfrastructure.Close()
	}
	books := liquidity.New(ctx, logger)
	sc.EnableExecutionLiquidity(books)

	go pac.Connect(ctx)
	go hl.Run(ctx)
	go ast.Run(ctx)
	go phx.Run(ctx)
	go sc.Run(ctx, 60*time.Second)
	go recorder.Run(ctx)
	go janitor.Run(ctx)
	go rollup.Run(ctx)
	go monitor.Run(ctx)

	var asterDataAgent *dataagent.Service
	if masterKey, keyErr := dataagent.ParseMasterKey(os.Getenv("ASTER_DATA_AGENT_MASTER_KEY")); keyErr != nil {
		logger.Warn("Aster data agent disabled", "reason", keyErr)
	} else if dataAgentStore, storeErr := dataagent.NewStore(database, operationalDatabase, masterKey); storeErr != nil {
		logger.Warn("Aster data agent disabled", "reason", storeErr)
	} else {
		asterDataAgent = dataagent.NewService(
			dataAgentStore, dataagent.NewDefaultClient(), liveexecutor.NewStore(database, operationalDatabase, logger), time.Now,
		)
		if err := asterDataAgent.SetAgentName(os.Getenv("ASTER_DATA_AGENT_NAME")); err != nil {
			logger.Warn("Aster data agent disabled", "reason", err)
			asterDataAgent = nil
		}
	}
	var asterReference *bracketcache.Cache
	referenceAccount := strings.TrimSpace(os.Getenv("ASTER_REFERENCE_ACCOUNT"))
	if referenceAccount != "" {
		if asterDataAgent == nil {
			logger.Warn("Aster reference leverage disabled", "reason", "data agent service unavailable")
		} else {
			asterReference = bracketcache.New(bracketcache.ReaderFunc(func(ctx context.Context) (asteraccount.LeverageBrackets, time.Time, error) {
				return asterDataAgent.ReadAllLeverageBrackets(ctx, referenceAccount)
			}), logger, time.Now)
			go asterReference.Run(ctx)
		}
	}

	// Live execution deps (non-custodial signing flow)
	phoenixAccounts := api.PhoenixAccountConfig{}
	if phoenixInfrastructure != nil {
		phoenixAccounts = api.PhoenixAccountConfig{Backend: phoenixInfrastructure, Markets: phx}
	}
	liveDeps := startLive(ctx, logger, database, operationalDatabase, sc, pac, hl, ast, liveAsterReader(asterDataAgent, referenceAccount), phoenixAccounts)
	productAnalytics := analytics.NewEmitter(logger, os.Getenv("POSTHOG_API_KEY"), os.Getenv("POSTHOG_HOST"))
	defer productAnalytics.Close()
	telegram := buildTelegramIntegration(logger, sc, database, operationalDatabase)

	srv := api.NewServer(ctx, logger, sc, executor, store, analyticsDatabase, liveDeps, jwtSecret, os.Getenv("ALLOWED_ORIGIN"), os.Getenv("BETA_COOKIE_NAME"))
	srv.EnableCloseBooks(books)
	if phoenixInfrastructure != nil {
		srv.EnablePhoenixInfrastructure(phoenixInfrastructure)
		if delegationStore, err := delegation.NewStore(database, operationalDatabase); err != nil {
			logger.Warn("Phoenix delegation disabled", "reason", err)
		} else {
			srv.EnablePhoenixDelegation(delegation.NewService(delegationStore, phoenixInfrastructure))
		}
	}
	if asterDataAgent != nil {
		srv.EnableAsterDataAgentProbe(dataagent.ExcludeProbeOwner(asterDataAgent, referenceAccount))
	}
	if asterReference != nil {
		srv.EnableAsterReferenceLeverage(asterReference)
	}
	srv.EnableProductAnalytics(productAnalytics)
	analyticsToken := os.Getenv("ANALYTICS_ACCESS_TOKEN")
	srv.EnableAnalyticsAccessToken(analyticsToken)
	if analyticsToken != "" {
		if reader, err := db.OpenReadOnly(dbPath); err != nil {
			logger.Warn("trading account report disabled", "err", err)
		} else {
			defer reader.Close()
			srv.EnableTradingAccounts(reader)
		}
	}
	srv.EnableAnalyticsDatabase(analyticsDatabase)
	if telegram != nil && telegram.links != nil {
		srv.EnableTelegramLinks(telegram.links)
	}
	handler := buildRootHandler(srv.Handler(), telegram)

	addr := envOr("ADDR", ":8080")
	logger.Info("starting server", "addr", addr, "env", env)

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		<-ctx.Done()
		logger.Info("shutting down")
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelShutdown()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			logger.Error("shutdown", "err", err)
		}
	}()

	if err := httpSrv.ListenAndServe(); err != http.ErrServerClosed {
		logger.Error("server error", "err", err)
		cancel()
		if phoenixInfrastructure != nil {
			phoenixInfrastructure.Close()
		}
		os.Exit(1)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
