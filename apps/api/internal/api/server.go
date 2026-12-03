package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/AndriyZaec/orbital-markets/apps/api/internal/analytics"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/api/middleware"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/domain"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/executor"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/paper"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/scanner"
	"github.com/AndriyZaec/orbital-markets/apps/api/internal/venue/aster/bracketcache"
)

type Server struct {
	ctx                   context.Context // server-lifetime context, not per-request
	scanner               *scanner.Scanner
	executor              *paper.Executor
	store                 *paper.DBStore
	analyticsDB           *sql.DB
	analyticsDBDisabled   bool
	liveStore             *executor.Store // always available when DB exists — read-only live position access
	live                  *LiveDeps       // nil = live execution endpoints disabled (venue clients not configured)
	closeMarkets          closeMarketSource
	closeBooks            closeBookSource
	logger                *slog.Logger
	mux                   *http.ServeMux
	handler               http.Handler // mux wrapped in middleware (recovery → logging → auth)
	recoveryOwner         string
	telegramLinks         TelegramLinker
	productAnalytics      *analytics.Emitter
	analyticsAccessToken  string
	asterDataAgent        AsterDataAgentProbe
	asterReference        *bracketcache.Cache
	phoenixInfrastructure PhoenixInfrastructure
	phoenixDelegation     PhoenixDelegation
	metricsMu             sync.Mutex
	metricsCache          *analytics.LiveMetrics
	metricsCachedAt       time.Time
	publicMetricsLogAt    time.Time
	weeklyAPRMu           sync.Mutex
	weeklyAPRCache        *analytics.WeeklyAPRReport
	weeklyAPRCachedAt     time.Time
	tradingAccounts       tradingAccountsCache
	signals               opportunitySignalProjection
	historyCache          *historyCache
}

// EnableProductAnalytics configures optional best-effort product milestone
// delivery. It must be called during startup, before Handler serves requests.
func (s *Server) EnableProductAnalytics(emitter *analytics.Emitter) {
	s.productAnalytics = emitter
}

func (s *Server) EnableAnalyticsAccessToken(token string) {
	s.analyticsAccessToken = token
}

func (s *Server) EnableAnalyticsDatabase(database *sql.DB) {
	s.analyticsDB = database
	s.analyticsDBDisabled = database == nil
}

func (s *Server) EnableAsterReferenceLeverage(cache *bracketcache.Cache) {
	s.asterReference = cache
}

func NewServer(
	ctx context.Context,
	logger *slog.Logger,
	sc *scanner.Scanner,
	exec *paper.Executor,
	store *paper.DBStore,
	database *sql.DB,
	live *LiveDeps,
	jwtSecret string,
	corsOrigin string,
	authCookieName ...string,
) *Server {
	// Live position store is always available for reads, even without venue clients.
	var ls *executor.Store
	if live != nil && live.liveStore != nil {
		ls = live.liveStore
	} else {
		ls = executor.NewStore(database, database, logger)
	}

	s := &Server{
		ctx:           ctx,
		scanner:       sc,
		executor:      exec,
		store:         store,
		analyticsDB:   database,
		liveStore:     ls,
		live:          live,
		closeMarkets:  sc,
		logger:        logger,
		mux:           http.NewServeMux(),
		recoveryOwner: uuid.NewString(),
		historyCache:  newHistoryCache(128),
	}
	if sc != nil && live != nil && live.modules != nil {
		sc.EnableAmountNormalization(live.modules.NormalizeHedgeAmount)
	}
	s.routes()

	// Middleware order on the request path: recovery → logging → CORS → auth → mux.
	// CORS sits before auth so preflight OPTIONS can succeed without a cookie.
	s.handler = middleware.Recovery(logger)(
		middleware.Logging(logger)(
			middleware.CORS(corsOrigin)(
				middleware.Auth(jwtSecret, logger, authCookieName...)(s.mux),
			),
		),
	)
	if live != nil {
		go s.runLiveSessionRecovery()
	}
	return s
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

// EnableTelegramLinks adds the beta-authenticated link-intent endpoint. It must
// be called during startup, before Handler begins serving requests.
func (s *Server) EnableTelegramLinks(links TelegramLinker) {
	if links == nil {
		return
	}
	s.telegramLinks = links
	s.mux.HandleFunc("POST /api/v1/telegram/link-intents", s.handleTelegramLinkIntent)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/access", s.handleAccess)
	s.mux.HandleFunc("GET /api/v1/markets", s.handleMarkets)
	s.mux.HandleFunc("GET /api/v1/opportunities", s.handleOpportunities)
	s.mux.HandleFunc("POST /api/v1/plan", s.handleBuildPlan)

	// Paper trading
	s.mux.HandleFunc("POST /api/v1/paper/open", s.handlePaperOpen)
	s.mux.HandleFunc("GET /api/v1/paper/positions", s.handlePaperPositions)
	s.mux.HandleFunc("GET /api/v1/paper/positions/", s.handlePaperPosition)
	s.mux.HandleFunc("POST /api/v1/paper/close/", s.handlePaperClose)

	// Analytics
	s.mux.HandleFunc("GET /api/v1/paper/analytics", s.handlePaperAnalytics)
	s.mux.HandleFunc("GET /api/v1/analytics", s.handleLiveAnalytics)
	s.mux.HandleFunc("GET /api/v1/analytics/weekly-apr", s.handleWeeklyAPR)
	s.mux.HandleFunc("GET /api/v1/analytics/trading-accounts", s.handleTradingAccounts)
	s.mux.HandleFunc("GET /api/v1/public/metrics", s.handlePublicMetrics)

	// Historical data
	s.mux.HandleFunc("GET /api/v1/history", s.handleHistory)

	// Live execution (non-custodial signing flow)
	s.mux.HandleFunc("POST /api/v1/live/prepare", s.handleLivePrepare)
	s.mux.HandleFunc("POST /api/v1/live/advance", s.handleLiveAdvance)
	s.mux.HandleFunc("GET /api/v1/live/sessions/", s.handleLiveSessionStatus)
	s.mux.HandleFunc("POST /api/v1/live/submit", s.handleLiveSubmit)
	s.mux.HandleFunc("GET /api/v1/live/balances", s.handleLiveBalances)
	s.mux.HandleFunc("GET /api/v1/live/phoenix/status", s.handlePhoenixInfrastructure)
	s.mux.HandleFunc("POST /api/v1/live/phoenix/delegation/prepare", s.handlePhoenixDelegationPrepare)
	s.mux.HandleFunc("POST /api/v1/live/phoenix/delegation/submit", s.handlePhoenixDelegationSubmit)
	s.mux.HandleFunc("POST /api/v1/live/phoenix/delegation/reconcile", s.handlePhoenixDelegationReconcile)
	s.mux.HandleFunc("POST /api/v1/live/phoenix/delegation/authority", s.handlePhoenixAuthority)
	s.mux.HandleFunc("GET /api/v1/live/accounts/events", s.handleLiveAccountEvents)
	s.mux.HandleFunc("GET /api/v1/live/events", s.handleLiveEvents)
	s.mux.HandleFunc("GET /api/v1/live/activity", s.handleLiveActivity)
	s.mux.HandleFunc("POST /api/v1/live/accounts/ensure", s.handleLiveAccountsEnsure)
	s.mux.HandleFunc("GET /api/v1/live/positions", s.handleLivePositions)
	s.mux.HandleFunc("GET /api/v1/live/positions/{id}/price-pnl", s.handlePositionPricePnLHistory)
	s.mux.HandleFunc("GET /api/v1/live/positions/", s.handleLivePosition)
	s.mux.HandleFunc("POST /api/v1/live/close/", s.handleLiveClose)
	s.mux.HandleFunc("POST /api/v1/live/kill", s.handleLiveKill)
	s.mux.HandleFunc("POST /api/v1/live/agents/aster/approve", s.handleAsterAgentApprove)
	s.mux.HandleFunc("GET /api/v1/live/agents/{venue}/approval-config", s.handleAgentApprovalConfig)
	s.mux.HandleFunc("POST /api/v1/live/agents/aster/reconcile", s.handleAsterAgentReconcile)
	s.mux.HandleFunc("POST /api/v1/live/aster/private/prepare", s.handleAsterPrivatePrepare)
	s.mux.HandleFunc("POST /api/v1/live/aster/private/submit", s.handleAsterPrivateSubmit)
	s.mux.HandleFunc("POST /api/v1/live/aster/account/prepare", s.handleAsterAccountPrepare)
	s.mux.HandleFunc("POST /api/v1/live/aster/data-agent/prepare", s.handleAsterDataAgentPrepare)
	s.mux.HandleFunc("POST /api/v1/live/aster/data-agent/authorize", s.handleAsterDataAgentAuthorize)
	s.mux.HandleFunc("POST /api/v1/live/aster/data-agent/validate", s.handleAsterDataAgentValidate)
	s.mux.HandleFunc("GET /api/v1/live/aster/data-agent/status", s.handleAsterDataAgentStatus)
	s.mux.HandleFunc("GET /api/v1/live/agents/aster/builder-approval", s.handleAsterBuilderApproval)
	s.mux.HandleFunc("POST /api/v1/live/aster/data-agent/run", s.handleAsterDataAgentRun)
	s.mux.HandleFunc("POST /api/v1/live/agents/hyperliquid/approve", s.handleHyperliquidAgentApprove)
	s.mux.HandleFunc("POST /api/v1/live/agents/hyperliquid/approve-builder-fee", s.handleHyperliquidBuilderFeeApprove)
	s.mux.HandleFunc("POST /api/v1/live/agents/pacifica/bind", s.handlePacificaAgentBind)
	s.mux.HandleFunc("POST /api/v1/live/agents/pacifica/revoke", s.handlePacificaAgentRevoke)
	s.mux.HandleFunc("POST /api/v1/live/agents/pacifica/approve-builder-code", s.handlePacificaBuilderCodeApprove)
	s.mux.HandleFunc("GET /api/v1/live/agents/pacifica/builder-code-approval", s.handlePacificaBuilderCodeApproval)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAccess(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMarkets(w http.ResponseWriter, r *http.Request) {
	data := s.scanner.MarketData(r.Context())
	writeJSON(w, http.StatusOK, data)
}

// Bounds for the ?limit query on GET /api/v1/opportunities. Default keeps the
// default response small (~100 rows) since the UI's default table shows far
// fewer; the cap protects against pathological requests. Invalid or missing
// values fall back to the default — never rejected.
const (
	opportunitiesDefaultLimit = 100
	opportunitiesMaxLimit     = 300
)

type marketLeverage struct {
	marketKey string
	maximum   int
}

func (s *Server) handleOpportunities(w http.ResponseWriter, r *http.Request) {
	limit := opportunitiesDefaultLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
			if limit > opportunitiesMaxLimit {
				limit = opportunitiesMaxLimit
			}
		}
	}
	opps := s.scanner.Opportunities()
	var asterReference bracketcache.Snapshot
	if s.asterReference != nil {
		asterReference = s.asterReference.Snapshot()
	}
	markets := make(map[string]marketLeverage)
	for _, snapshot := range s.scanner.MarketData(r.Context()) {
		if snapshot.Venue == "aster" && !(snapshot.BidPrice > 0 && snapshot.AskPrice > 0 && snapshot.BidSize > 0 && snapshot.AskSize > 0) {
			continue
		}
		key := strings.ToLower(snapshot.Venue) + "\x00" + strings.ToUpper(snapshot.Asset)
		markets[key] = marketLeverage{marketKey: snapshot.MarketKey, maximum: snapshot.MaxLeverage}
	}
	// A cached scan can still advertise Aster after its current snapshots become
	// unavailable. Omit those rows rather than exposing loading/health states.
	visible := opps[:0]
	for _, opp := range opps {
		if opp.VenuePair.VenueA == "aster" || opp.VenuePair.VenueB == "aster" {
			_, ready := markets["aster\x00"+strings.ToUpper(opp.Asset)]
			if !ready || opp.Status != domain.OpportunityAvailable {
				continue
			}
		}
		visible = append(visible, opp)
	}
	opps = visible
	for i := range opps {
		keyA := strings.ToLower(opps[i].VenuePair.VenueA) + "\x00" + strings.ToUpper(opps[i].Asset)
		keyB := strings.ToLower(opps[i].VenuePair.VenueB) + "\x00" + strings.ToUpper(opps[i].Asset)
		marketA, foundA := markets[keyA]
		marketB, foundB := markets[keyB]
		capabilityA := publicLeverageCapability(opps[i].VenuePair.VenueA, marketA, foundA, opps[i].RecommendedNotional, asterReference)
		capabilityB := publicLeverageCapability(opps[i].VenuePair.VenueB, marketB, foundB, opps[i].RecommendedNotional, asterReference)
		opps[i].LeverageCapabilities = map[string]domain.LeverageCapability{
			opps[i].VenuePair.VenueA: capabilityA,
			opps[i].VenuePair.VenueB: capabilityB,
		}
		if capabilityA.Maximum != nil && capabilityB.Maximum != nil {
			opps[i].MaxLeverage = min(*capabilityA.Maximum, *capabilityB.Maximum)
		} else {
			opps[i].MaxLeverage = 0
		}
	}
	responses, err := s.opportunitiesWithSignals(r.Context(), opps)
	if err != nil {
		s.logger.Warn("opportunities: load 7d signals", "err", err)
		responses = opportunityResponses(opps, nil, 0, 0, true, true)
	}
	if len(responses) > limit {
		responses = responses[:limit]
	}
	writeJSON(w, http.StatusOK, responses)
}

func (s *Server) handleBuildPlan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OpportunityID     string              `json:"opportunity_id"`
		Leverage          float64             `json:"leverage"`
		RequestedNotional *float64            `json:"requested_notional,omitempty"`
		Accounts          uniqueVenueBindings `json:"accounts,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	if req.OpportunityID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "opportunity_id required"})
		return
	}
	// Explicitly-supplied notional must be positive; absent is fine (falls back to recommended).
	if req.RequestedNotional != nil && *req.RequestedNotional <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "requested_notional must be positive"})
		return
	}
	var notional float64
	if req.RequestedNotional != nil {
		notional = *req.RequestedNotional
	}
	accounts, err := normalizeVenueBindings("accounts", req.Accounts)
	if err != nil || (liveVenueBindings{Accounts: accounts}).requireAccountsWithin(supportedLiveVenues) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid account bindings"})
		return
	}
	plan, err := s.scanner.BuildPlanWithLeverageCaps(
		r.Context(), req.OpportunityID, req.Leverage, notional,
		s.live.accountLeverageResolver(accounts),
	)
	if err != nil {
		s.logger.Error("build plan", "err", err)
		writePlanError(w, http.StatusUnprocessableEntity, err)
		return
	}

	writeJSON(w, http.StatusOK, plan)
}

func writePlanError(w http.ResponseWriter, status int, err error) {
	if writeOpenBlockedError(w, err) {
		return
	}
	var opportunityStatusErr *scanner.OpportunityStatusError
	if errors.As(err, &opportunityStatusErr) {
		writeJSON(w, status, map[string]any{
			"error":                err.Error(),
			"opportunity_status":   opportunityStatusErr.Status,
			"availability_reasons": opportunityStatusErr.Reasons,
		})
		return
	}
	var capabilityErr *scanner.LeverageCapabilityError
	if errors.As(err, &capabilityErr) {
		writeJSON(w, status, map[string]any{
			"error":      err.Error(),
			"venue":      capabilityErr.Venue,
			"symbol":     capabilityErr.Symbol,
			"capability": capabilityErr.Capability,
			"retryable":  capabilityErr.Retryable(),
		})
		return
	}
	var leverageErr *scanner.LeverageRangeError
	if errors.As(err, &leverageErr) {
		writeJSON(w, status, map[string]any{
			"error":             err.Error(),
			"pair_max_leverage": leverageErr.PairMax,
		})
		return
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func publicLeverageCapability(
	venueName string,
	market marketLeverage,
	found bool,
	notional float64,
	asterReference bracketcache.Snapshot,
) domain.LeverageCapability {
	if strings.EqualFold(venueName, "aster") && found {
		return asterReference.Capability(market.marketKey, notional)
	}
	if !found || market.maximum <= 0 {
		if strings.EqualFold(venueName, "aster") {
			return domain.LeverageCapability{Status: domain.LeverageCapabilityUnsupported, RequestedNotional: notional, Reason: domain.LeverageReasonReferenceUnavailable}
		}
		return domain.LeverageCapability{Status: domain.LeverageCapabilityMissing, RequestedNotional: notional, Reason: domain.LeverageReasonBracketMissing}
	}
	maximum := market.maximum
	return domain.LeverageCapability{
		Status: domain.LeverageCapabilityKnown, Maximum: &maximum, RequestedNotional: notional,
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
