package analytics

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

func TestTradingAccountsReportsExecutedVolumeByPairAndCountsPnLOnce(t *testing.T) {
	database, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	_, err = database.Exec(`
CREATE TABLE live_positions (id TEXT PRIMARY KEY, account_bindings_key TEXT, asset TEXT, state TEXT, total_pnl REAL);
CREATE TABLE live_fills (position_id TEXT, filled_amount REAL, avg_fill_price REAL, filled INTEGER);
CREATE TABLE live_close_outcomes (position_id TEXT, filled_amount REAL, avg_fill_price REAL, resolved INTEGER);
INSERT INTO live_positions VALUES
  ('sol-1', '{"aster":"0xalpha","pacifica":"wallet1"}', 'SOL', 'closed', -7),
  ('sol-2', '{"aster":"0xalpha","pacifica":"wallet1"}', 'SOL', 'closed', 3),
  ('btc', '{"aster":"0xalpha","pacifica":"wallet1"}', 'BTC', 'open', 1000),
  ('other', '{"aster":"0xbeta","pacifica":"wallet1"}', 'SOL', 'open', 5),
  ('legacy', '', 'SOL', 'closed', 500);
INSERT INTO live_fills VALUES
  ('sol-1', 2, 100, 1), ('sol-1', 2, 101, 1), ('sol-2', 1, 50, 1),
  ('btc', 1, 20, 1), ('btc', 10, 20, 0), ('other', 1, 10, 1), ('legacy', 1, 500, 1);
INSERT INTO live_close_outcomes VALUES
  ('sol-1', 2, 102, 1), ('sol-1', 2, 103, 1), ('sol-2', 1, 500, 0);`)
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := LoadTradingAccounts(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 2 || accounts[0].Accounts["aster"] != "0xalpha" || accounts[1].Accounts["aster"] != "0xbeta" {
		t.Fatalf("expected two separate account combinations ranked by volume: %+v", accounts)
	}
	first := accounts[0]
	if first.OpenVolume != 472 || first.CloseVolume != 410 || first.Positions != 3 || first.ClosedPositions != 2 || first.ClosedPnL == nil || *first.ClosedPnL != -4 {
		t.Fatalf("unexpected first account totals: %+v", first.TradingTotals)
	}
	if len(first.Pairs) != 2 || first.Pairs[0].Asset != "BTC" || first.Pairs[0].ClosedPnL != nil || first.Pairs[1].Asset != "SOL" || first.Pairs[1].OpenVolume != 452 || first.Pairs[1].CloseVolume != 410 {
		t.Fatalf("unexpected pair breakdown: %+v", first.Pairs)
	}
}
