package api

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AndriyZaec/orbital-markets/apps/api/internal/analytics"
)

const (
	tradingAccountsTTL      = 5 * time.Minute
	tradingAccountsTimeout  = time.Second
	tradingAccountsBackoff  = 30 * time.Second
	tradingAccountsPageSize = 25
)

type tradingAccountsSnapshot struct {
	generatedAt time.Time
	accounts    []analytics.TradingAccount
}

type tradingAccountsCache struct {
	db          *sql.DB // dedicated reader, configured before serving requests
	mu          sync.Mutex
	snapshot    *tradingAccountsSnapshot
	refreshing  bool
	nextAttempt time.Time
}

func (s *Server) EnableTradingAccounts(database *sql.DB) {
	s.tradingAccounts.db = database
}

func (s *Server) handleTradingAccounts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if strings.TrimSpace(s.analyticsAccessToken) == "" || !s.analyticsTokenMatches(r) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	page := 1
	if value := r.URL.Query().Get("page"); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 32)
		if err != nil || parsed < 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid page"})
			return
		}
		page = int(parsed)
	}
	snapshot := s.loadTradingAccounts(r.Context())
	if snapshot == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Trading account report temporarily unavailable. Try again shortly."})
		return
	}
	start := len(snapshot.accounts)
	if page-1 <= start/tradingAccountsPageSize {
		start = (page - 1) * tradingAccountsPageSize
	}
	end := min(start+tradingAccountsPageSize, len(snapshot.accounts))
	writeJSON(w, http.StatusOK, struct {
		GeneratedAt time.Time                  `json:"generated_at"`
		Accounts    []analytics.TradingAccount `json:"accounts"`
		HasMore     bool                       `json:"has_more"`
	}{snapshot.generatedAt, snapshot.accounts[start:end], end < len(snapshot.accounts)})
}

func (s *Server) loadTradingAccounts(parent context.Context) *tradingAccountsSnapshot {
	c := &s.tradingAccounts
	if c.db == nil {
		return nil
	}
	c.mu.Lock()
	now := time.Now()
	if c.refreshing || now.Before(c.nextAttempt) {
		current := c.snapshot
		c.mu.Unlock()
		return current
	}
	c.refreshing = true
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(parent, tradingAccountsTimeout)
	defer cancel()
	accounts, err := analytics.LoadTradingAccounts(ctx, c.db)
	if err != nil {
		s.logger.Warn("trading account report refresh failed", "err", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshing = false
	if err != nil {
		c.nextAttempt = time.Now().Add(tradingAccountsBackoff)
	} else {
		c.snapshot = &tradingAccountsSnapshot{generatedAt: now.UTC(), accounts: accounts}
		c.nextAttempt = time.Now().Add(tradingAccountsTTL)
	}
	return c.snapshot
}
