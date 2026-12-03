package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndriyZaec/orbital-markets/apps/api/internal/db"
)

func TestTradingAccountsRouteRequiresTokenAndIsolatesContendedRefresh(t *testing.T) {
	const path = "/api/v1/analytics/trading-accounts"
	const token = "service-token"
	dbPath := filepath.Join(t.TempDir(), "trading.db")
	handles, err := db.OpenHandles(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer handles.Close()
	reader, err := db.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	server := NewServer(context.Background(), slog.Default(), nil, nil, nil, handles.Analytics, nil, "beta-secret", "")
	server.EnableTradingAccounts(reader)
	request := func(suffix, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path+suffix, nil)
		r.Header.Set("X-Analytics-Token", auth)
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, r)
		return w
	}
	if w := request("", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unset token should fail closed, got %d", w.Code)
	}
	server.EnableAnalyticsAccessToken(token)
	if w := request("", "wrong"); w.Code != http.StatusNotFound {
		t.Fatalf("invalid token status: %d", w.Code)
	}
	if w := request("?page=-1", token); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid page status: %d", w.Code)
	}
	first := request("", token)
	var result struct {
		GeneratedAt time.Time `json:"generated_at"`
	}
	if first.Code != http.StatusOK || first.Header().Get("Cache-Control") != "no-store" || !strings.Contains(first.Body.String(), `"accounts":[]`) {
		t.Fatalf("unexpected first response: %d %s", first.Code, first.Body.String())
	}
	if err := json.Unmarshal(first.Body.Bytes(), &result); err != nil || result.GeneratedAt.IsZero() {
		t.Fatalf("missing snapshot timestamp: %s", first.Body.String())
	}
	// Occupy the dedicated connection to make the refresh hit its deadline.
	// Operational reads and trade writes should still have their own connections.
	conn, err := reader.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	server.tradingAccounts.nextAttempt = time.Time{}
	waitCount := reader.Stats().WaitCount
	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() { finished <- request("", token) }()
	deadline := time.Now().Add(tradingAccountsTimeout)
	for reader.Stats().WaitCount == waitCount && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if reader.Stats().WaitCount == waitCount {
		t.Fatal("refresh did not attempt to use the dedicated reader")
	}
	if concurrent := request("", token); concurrent.Body.String() != first.Body.String() {
		t.Fatalf("concurrent request failed to serve the cached snapshot: %d %s", concurrent.Code, concurrent.Body.String())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := handles.Writer.ExecContext(ctx, `CREATE TABLE writer_probe (value INTEGER)`); err != nil {
		t.Fatalf("write blocked while report reader was occupied: %v", err)
	}
	var count int
	if err := handles.Operational.QueryRowContext(ctx, `SELECT count(*) FROM writer_probe`).Scan(&count); err != nil {
		t.Fatalf("operational read blocked while report reader was occupied: %v", err)
	}
	var stale *httptest.ResponseRecorder
	select {
	case stale = <-finished:
	case <-time.After(2 * tradingAccountsTimeout):
		t.Fatal("report refresh did not time out")
	}
	if stale.Code != http.StatusOK || stale.Body.String() != first.Body.String() {
		t.Fatalf("failed report refresh should keep the last snapshot: %d %s", stale.Code, stale.Body.String())
	}
}
