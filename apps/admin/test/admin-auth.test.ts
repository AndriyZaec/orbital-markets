import { afterEach, describe, expect, it, vi } from 'vitest'
import worker from '../worker/index'
import type { Env } from '../worker/types'

const adminToken = 'test-admin-token'

afterEach(() => vi.unstubAllGlobals())

function testEnv(): Env {
  return {
    ASSETS: { fetch: async () => new Response('asset') } as Fetcher,
    BETA_INVITES: {} as KVNamespace,
    WAITLIST_DB: {} as D1Database,
    ADMIN_TOKEN: adminToken,
  }
}

describe('admin token boundary', () => {
  it('serves the login shell without exposing admin data', async () => {
    const response = await worker.fetch(new Request('https://admin.orbitalmarkets.xyz/'), testEnv())
    expect(response.status).toBe(200)
    expect(await response.text()).toBe('asset')
  })

  it('rejects API requests without an admin token', async () => {
    const response = await worker.fetch(new Request('https://admin.orbitalmarkets.xyz/api/admin/v1/me'), testEnv())
    expect(response.status).toBe(401)
    expect(await response.json()).toEqual({
      error: 'admin_authentication_required',
      message: 'An admin token is required.',
    })
    expect(response.headers.get('cache-control')).toBe('no-store')
    expect(response.headers.get('x-request-id')).toBeTruthy()
  })

  it('accepts the configured bearer token and returns the operator identity', async () => {
    const response = await worker.fetch(new Request('https://admin.orbitalmarkets.xyz/api/admin/v1/me', {
      headers: { Authorization: `Bearer ${adminToken}` },
    }), testEnv())
    expect(response.status).toBe(200)
    expect(await response.json()).toEqual({ email: 'admin' })
  })

  it('rejects an invalid bearer token', async () => {
    const response = await worker.fetch(new Request('https://admin.orbitalmarkets.xyz/api/admin/v1/me', {
      headers: { Authorization: 'Bearer wrong-token' },
    }), testEnv())
    expect(response.status).toBe(403)
    expect(await response.json()).toEqual({
      error: 'admin_token_invalid',
      message: 'The admin token is invalid.',
    })
  })

  it('proxies weekly APR with the server-side analytics token', async () => {
    const upstream = vi.fn(async () => new Response(JSON.stringify({ generated_at: '2026-09-02T12:00:00Z', rows: [] }), {
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', upstream)
    const configured = {
      ...testEnv(),
      ANALYTICS_API_URL: 'https://api.orbitalmarkets.xyz/',
      ANALYTICS_API_TOKEN: 'analytics-secret',
    }

    const response = await worker.fetch(new Request('https://admin.orbitalmarkets.xyz/api/admin/v1/weekly-apr', {
      headers: { Authorization: `Bearer ${adminToken}` },
    }), configured)

    expect(response.status).toBe(200)
    expect(upstream).toHaveBeenCalledWith('https://api.orbitalmarkets.xyz/api/v1/analytics/weekly-apr', {
      headers: { 'x-analytics-token': 'analytics-secret' },
    })
  })

  it('only proxies the trading account page for an authenticated operator', async () => {
    const upstream = vi.fn(async () => Response.json({ accounts: [], has_more: false }))
    vi.stubGlobal('fetch', upstream)
    const configured = {
      ...testEnv(),
      ANALYTICS_API_URL: 'https://api.orbitalmarkets.xyz/',
      ANALYTICS_API_TOKEN: 'analytics-secret',
    }
    const url = 'https://admin.orbitalmarkets.xyz/api/admin/v1/trading-accounts?page=2'
    expect((await worker.fetch(new Request(url), configured)).status).toBe(401)
    expect(upstream).not.toHaveBeenCalled()

    const response = await worker.fetch(new Request(url, {
      headers: { Authorization: `Bearer ${adminToken}` },
    }), configured)
    expect(response.status).toBe(200)
    expect(response.headers.get('cache-control')).toBe('no-store')
    expect(upstream).toHaveBeenCalledWith('https://api.orbitalmarkets.xyz/api/v1/analytics/trading-accounts?page=2', {
      headers: { 'x-analytics-token': 'analytics-secret' },
    })
  })
})
