package analytics

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
)

type TradingAccount struct {
	Accounts map[string]string `json:"accounts"`
	TradingTotals
	Pairs []TradingPair `json:"pairs"`
}

type TradingPair struct {
	Asset string `json:"asset"`
	TradingTotals
}

type TradingTotals struct {
	OpenVolume      float64  `json:"open_volume"`
	CloseVolume     float64  `json:"close_volume"`
	Positions       int      `json:"positions"`
	ClosedPositions int      `json:"closed_positions"`
	ClosedPnL       *float64 `json:"closed_pnl"`
}

func (m TradingTotals) volume() float64 { return m.OpenVolume + m.CloseVolume }

// Aggregate fills by position before summing position PnL so multiple fills
// never multiply PnL. The two fill lookups use the existing position indexes.
const tradingAccountsQuery = `
WITH positions AS MATERIALIZED (
    SELECT p.account_bindings_key AS account_key, p.asset, p.state, p.total_pnl,
        COALESCE((SELECT SUM(f.filled_amount * f.avg_fill_price)
                  FROM live_fills f WHERE f.position_id = p.id AND f.filled = 1
                    AND f.filled_amount > 0 AND f.avg_fill_price > 0), 0) AS open_volume,
        COALESCE((SELECT SUM(c.filled_amount * c.avg_fill_price)
                  FROM live_close_outcomes c WHERE c.position_id = p.id AND c.resolved = 1
                    AND c.filled_amount > 0 AND c.avg_fill_price > 0), 0) AS close_volume
    FROM live_positions p
    WHERE p.account_bindings_key != ''
)
SELECT account_key, asset, SUM(open_volume), SUM(close_volume), COUNT(*),
       COUNT(CASE WHEN state = 'closed' THEN 1 END),
       SUM(CASE WHEN state = 'closed' THEN total_pnl END)
FROM positions
WHERE open_volume > 0 OR close_volume > 0
GROUP BY account_key, asset
ORDER BY account_key, asset;`

// LoadTradingAccounts reports Orbital executions grouped by the two persisted
// venue accounts. Positions without recorded bindings cannot be attributed.
func LoadTradingAccounts(ctx context.Context, db *sql.DB) ([]TradingAccount, error) {
	rows, err := db.QueryContext(ctx, tradingAccountsQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]TradingAccount, 0)
	lastKey := ""
	var account *TradingAccount
	for rows.Next() {
		var key string
		var pair TradingPair
		if err := rows.Scan(&key, &pair.Asset, &pair.OpenVolume, &pair.CloseVolume, &pair.Positions, &pair.ClosedPositions, &pair.ClosedPnL); err != nil {
			return nil, err
		}
		if key != lastKey {
			lastKey, account = key, nil
			var bindings map[string]string
			if json.Unmarshal([]byte(key), &bindings) == nil && len(bindings) == 2 {
				result = append(result, TradingAccount{Accounts: bindings})
				account = &result[len(result)-1]
			}
		}
		if account == nil {
			continue
		}
		account.Pairs = append(account.Pairs, pair)
		account.OpenVolume += pair.OpenVolume
		account.CloseVolume += pair.CloseVolume
		account.Positions += pair.Positions
		account.ClosedPositions += pair.ClosedPositions
		if pair.ClosedPnL != nil {
			if account.ClosedPnL == nil {
				account.ClosedPnL = new(float64)
			}
			*account.ClosedPnL += *pair.ClosedPnL
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(result, func(i, j int) bool { return result[i].volume() > result[j].volume() })
	return result, nil
}
