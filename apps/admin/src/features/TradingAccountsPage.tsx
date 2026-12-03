import { Fragment, useEffect, useState } from 'react'
import { getTradingAccounts, type TradingAccountsReport, type TradingTotals } from '../api'

const usd = new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD' })

export function TradingAccountsPage() {
  const [page, setPage] = useState(1)
  const [refresh, setRefresh] = useState(0)
  const [data, setData] = useState<TradingAccountsReport | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState(false)
  const [expanded, setExpanded] = useState<string | null>(null)

  useEffect(() => {
    const controller = new AbortController()
    getTradingAccounts(page, controller.signal)
      .then((report) => { if (!controller.signal.aborted) setData(report) })
      .catch(() => { if (!controller.signal.aborted) setError(true) })
      .finally(() => { if (!controller.signal.aborted) setLoading(false) })
    return () => controller.abort()
  }, [page, refresh])

  function load(nextPage: number) {
    setError(false)
    setLoading(true)
    if (nextPage === page) setRefresh((value) => value + 1)
    else {
      setData(null)
      setExpanded(null)
      setPage(nextPage)
    }
  }

  return <div className="feature-page">
    <div className="feature-heading">
      <div>
        <span className="panel-kicker">All-time Orbital activity</span>
        <h2>Trading accounts</h2>
        <p>Grouped by the two venue accounts used for a hedge. Volume counts executed opens and closes on both venues. Closed PnL is the recorded position total.</p>
      </div>
      {data && <span className="count-badge">Snapshot {new Date(data.generated_at).toLocaleString()}</span>}
    </div>
    {error && <div className="error-panel"><p>Trading account report is unavailable.</p><button type="button" onClick={() => load(page)}>Try again</button></div>}
    <div className="table-wrap" aria-busy={loading}>
      <table>
        <thead><tr><th scope="col">Venue accounts / pair</th><th scope="col">Volume</th><th scope="col">Open volume</th><th scope="col">Close volume</th><th scope="col">Positions</th><th scope="col">Closed PnL</th></tr></thead>
        <tbody>
          {loading && !data && <tr><td className="table-state" colSpan={6}>Loading trading accounts…</td></tr>}
          {!loading && !error && data?.accounts.length === 0 && <tr><td className="table-state" colSpan={6}>No trading accounts on this page.</td></tr>}
          {data?.accounts.map((account) => {
            const bindings = Object.entries(account.accounts).sort(([a], [b]) => a.localeCompare(b))
            const key = JSON.stringify(bindings)
            const isExpanded = expanded === key
            return <Fragment key={key}>
              <tr>
                <th scope="row" className="trading-account-cell">
                  {bindings.map(([venue, address]) => <div className="trading-account-binding" key={venue}><span>{venue}</span> <code>{address}</code></div>)}
                  <button type="button" className="icon-action" aria-expanded={isExpanded} onClick={() => setExpanded(isExpanded ? null : key)}>
                    {isExpanded ? 'Hide' : 'Show'} {account.pairs.length} {account.pairs.length === 1 ? 'pair' : 'pairs'}
                  </button>
                </th>
                <TotalsCells totals={account} />
              </tr>
              {isExpanded && account.pairs.map((pair) => <tr className="trading-pair-row" key={pair.asset}>
                <th scope="row">{pair.asset} perp</th><TotalsCells totals={pair} />
              </tr>)}
            </Fragment>
          })}
        </tbody>
      </table>
    </div>
    {(page > 1 || data?.has_more) && <div className="trading-pagination">
      <button type="button" className="load-more" disabled={loading || page === 1} onClick={() => load(page - 1)}>Previous</button>
      <span>Page {page}</span>
      <button type="button" className="load-more" disabled={loading || !data?.has_more} onClick={() => load(page + 1)}>Next</button>
    </div>}
  </div>
}

function TotalsCells({ totals }: { totals: TradingTotals }) {
  return <>
    <td>{usd.format(totals.open_volume + totals.close_volume)}</td>
    <td>{usd.format(totals.open_volume)}</td>
    <td>{usd.format(totals.close_volume)}</td>
    <td>{totals.positions} <span className="muted">({totals.closed_positions} closed)</span></td>
    <td>{totals.closed_pnl === null ? '—' : usd.format(totals.closed_pnl)}</td>
  </>
}
