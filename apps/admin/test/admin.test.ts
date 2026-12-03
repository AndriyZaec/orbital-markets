import { env } from 'cloudflare:workers'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { handleInviteRoute } from '../worker/features/invites/routes'
import { handleWaitlistRoute } from '../worker/features/waitlist/routes'
import type { Env } from '../worker/types'

const actor = { email: 'operator@example.com' }
const failedDeliveryActor = { email: 'delivery-operator@example.com' }
const testEnv = env as unknown as Env

beforeEach(async () => {
  await env.WAITLIST_DB.batch([
    env.WAITLIST_DB.prepare('DELETE FROM admin_actions'),
    env.WAITLIST_DB.prepare('DELETE FROM beta_invites'),
    env.WAITLIST_DB.prepare('DELETE FROM waitlist_entries'),
  ])
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

async function addEntry(id: string, status = 'pending'): Promise<void> {
  const timestamp = Math.floor(Date.now() / 1_000)
  await env.WAITLIST_DB.prepare(
    `INSERT INTO waitlist_entries
      (id, email, profile, monthly_volume, source, status, created_at, updated_at)
     VALUES (?, ?, 'active_trader', '100k_1m', 'landing', ?, ?, ?)`,
  ).bind(id, `${id}@example.com`, status, timestamp, timestamp).run()
}

function request(path: string, init: RequestInit = {}): Request {
  return new Request(`https://admin.orbitalmarkets.xyz/api/admin/v1${path}`, init)
}

describe('waitlist admin operations', () => {
  it('lists filtered entries and approves with an audited idempotent transition', async () => {
    await addEntry('pending-one')
    await addEntry('approved-one', 'approved')
    const list = await handleWaitlistRoute(request('/waitlist?status=pending'), testEnv, actor, '/waitlist')
    expect((await list.json()).items).toHaveLength(1)

    const init = { method: 'POST', headers: { 'Idempotency-Key': 'approve-key-1' } }
    const response = await handleWaitlistRoute(request('/waitlist/pending-one/approve', init), testEnv, actor, '/waitlist/pending-one/approve')
    expect(response.status).toBe(200)
    const retry = await handleWaitlistRoute(request('/waitlist/pending-one/approve', init), testEnv, actor, '/waitlist/pending-one/approve')
    expect(await retry.json()).toMatchObject({ ok: true, idempotent: true, status: 'approved' })
    expect(await env.WAITLIST_DB.prepare('SELECT status FROM waitlist_entries WHERE id = ?').bind('pending-one').first()).toEqual({ status: 'approved' })
    expect(await env.WAITLIST_DB.prepare('SELECT COUNT(*) AS count FROM admin_actions').first()).toEqual({ count: 1 })
  })

  it('rejects transitions from a non-pending state and bulk-mutation partial selections', async () => {
    await addEntry('already-approved', 'approved')
    const response = await handleWaitlistRoute(request('/waitlist/already-approved/reject', { method: 'POST', headers: { 'Idempotency-Key': 'reject-key-1' } }), testEnv, actor, '/waitlist/already-approved/reject')
    expect(response.status).toBe(409)
    expect(await response.json()).toMatchObject({ error: 'invalid_state' })

    const bulk = await handleWaitlistRoute(request('/waitlist/bulk-approve', { method: 'POST', headers: { 'Idempotency-Key': 'bulk-key-1', 'content-type': 'application/json' }, body: JSON.stringify({ ids: ['missing'] }) }), testEnv, actor, '/waitlist/bulk-approve')
    expect(bulk.status).toBe(409)
  })
})

describe('invite lifecycle', () => {
  it('writes the invite to D1 and KV, then sends a new code after revoke', async () => {
    await addEntry('invite-owner', 'approved')
    const send = vi.fn(async () => new Response(JSON.stringify({ id: 'message-1' }), { status: 200 }))
    vi.stubGlobal('fetch', send)
    const inviteEnv = { ...testEnv, RESEND_API_KEY: 're_test', RESEND_API_URL: 'https://api.resend.com/emails', INVITE_FROM_EMAIL: 'Orbital Markets <support@beta.orbitalmarkets.xyz>', APP_ORIGIN: 'https://app.orbitalmarkets.xyz', INVITE_SENDING_ENABLED: 'true' } as Env
    const issue = await handleInviteRoute(request('/waitlist/invite-owner/invites', { method: 'POST', headers: { 'Idempotency-Key': 'issue-key-1' } }), inviteEnv, actor, '/waitlist/invite-owner/invites')
    expect(issue.status).toBe(200)
    const issued = (await issue.json()).invite as { id: string; code: string; status: string }
    expect(issued.status).toBe('sent')
    expect(send).toHaveBeenCalledWith('https://api.resend.com/emails', expect.objectContaining({ method: 'POST', body: expect.stringContaining(issued.code) }))
    expect(await env.BETA_INVITES.get(`invite:${issued.code}`)).toContain('invite-owner')

    await env.WAITLIST_DB.prepare("UPDATE beta_invites SET status = 'redeemed' WHERE id = ?").bind(issued.id).run()
    const issuePath = '/waitlist/invite-owner/invites'
    const replacementInit = { method: 'POST', headers: { 'Idempotency-Key': 'issue-replacement-key' } }
    const anotherActor = { email: 'replacement-operator@example.com' }
    const blocked = await handleInviteRoute(request(issuePath, replacementInit), inviteEnv, anotherActor, issuePath)
    expect(blocked.status).toBe(409)
    expect(send).toHaveBeenCalledTimes(1)

    const revoke = await handleInviteRoute(request(`/invites/${issued.id}/revoke`, { method: 'POST', headers: { 'Idempotency-Key': 'revoke-key-1' } }), inviteEnv, actor, `/invites/${issued.id}/revoke`)
    expect(revoke.status).toBe(200)
    expect(await env.BETA_INVITES.get(`invite:${issued.code}`)).toContain('revoked_at')
    expect(await env.WAITLIST_DB.prepare('SELECT status FROM beta_invites WHERE id = ?').bind(issued.id).first()).toEqual({ status: 'revoked' })

    const replacement = await handleInviteRoute(request(issuePath, replacementInit), inviteEnv, anotherActor, issuePath)
    expect(replacement.status).toBe(200)
    const body = await replacement.json()
    expect(body).toMatchObject({ invite: { status: 'sent', waitlist_entry_id: 'invite-owner' } })
    expect(body.invite.code).not.toBe(issued.code)
    expect(await env.BETA_INVITES.get(`invite:${body.invite.code}`)).toContain('invite-owner')
    expect(await env.BETA_INVITES.get(`invite:${issued.code}`)).toContain('revoked_at')
    const replay = await handleInviteRoute(request(issuePath, replacementInit), inviteEnv, anotherActor, issuePath)
    expect(await replay.json()).toMatchObject({ invite: { code: body.invite.code, idempotent: true } })
    expect(send).toHaveBeenCalledTimes(2)
  })

  it('preserves a delivery failure for a safe resend', async () => {
    await addEntry('failed-owner', 'approved')
    const send = vi.fn().mockRejectedValueOnce(new Error('provider rejected message')).mockResolvedValue(new Response(JSON.stringify({ id: 'message-2' }), { status: 200 }))
    vi.stubGlobal('fetch', send)
    const inviteEnv = { ...testEnv, RESEND_API_KEY: 're_test', RESEND_API_URL: 'https://api.resend.com/emails', INVITE_FROM_EMAIL: 'Orbital Markets <support@beta.orbitalmarkets.xyz>', APP_ORIGIN: 'https://app.orbitalmarkets.xyz', INVITE_SENDING_ENABLED: 'true' } as Env
    const first = await handleInviteRoute(request('/waitlist/failed-owner/invites', { method: 'POST', headers: { 'Idempotency-Key': 'issue-key-2' } }), inviteEnv, failedDeliveryActor, '/waitlist/failed-owner/invites')
    expect(first.status).toBe(502)
    const invite = await env.WAITLIST_DB.prepare('SELECT id, status, delivery_attempts FROM beta_invites').first<{ id: string; status: string; delivery_attempts: number }>()
    expect(invite).toMatchObject({ status: 'delivery_failed', delivery_attempts: 1 })

    const retry = await handleInviteRoute(request(`/invites/${invite!.id}/resend`, { method: 'POST', headers: { 'Idempotency-Key': 'resend-key-2' } }), inviteEnv, failedDeliveryActor, `/invites/${invite!.id}/resend`)
    expect(retry.status).toBe(200)
    expect(await env.WAITLIST_DB.prepare('SELECT status, delivery_attempts FROM beta_invites').first()).toEqual({ status: 'sent', delivery_attempts: 2 })
  })

  it('does not let concurrent resends overwrite an active delivery claim', async () => {
    await addEntry('concurrent-owner', 'approved')
    let release!: () => void
    const waiting = new Promise<void>((resolve) => { release = resolve })
    const send = vi.fn(async () => { await waiting; return new Response(JSON.stringify({ id: 'message-concurrent' }), { status: 200 }) })
    vi.stubGlobal('fetch', send)
    const inviteEnv = { ...testEnv, RESEND_API_KEY: 're_test', RESEND_API_URL: 'https://api.resend.com/emails', INVITE_FROM_EMAIL: 'Orbital Markets <support@beta.orbitalmarkets.xyz>', APP_ORIGIN: 'https://app.orbitalmarkets.xyz', INVITE_SENDING_ENABLED: 'true' } as Env
    const firstPromise = handleInviteRoute(request('/waitlist/concurrent-owner/invites', { method: 'POST', headers: { 'Idempotency-Key': 'issue-key-3' } }), inviteEnv, actor, '/waitlist/concurrent-owner/invites')
    await new Promise((resolve) => setTimeout(resolve, 0))
    const invite = await env.WAITLIST_DB.prepare('SELECT id FROM beta_invites').first<{ id: string }>()
    const secondPromise = handleInviteRoute(request(`/invites/${invite!.id}/resend`, { method: 'POST', headers: { 'Idempotency-Key': 'resend-key-3' } }), inviteEnv, actor, `/invites/${invite!.id}/resend`)
    const second = await secondPromise
    expect(second.status).toBe(409)
    release()
    expect((await firstPromise).status).toBe(200)
    expect(await env.WAITLIST_DB.prepare('SELECT status FROM beta_invites').first()).toEqual({ status: 'sent' })
    expect(send).toHaveBeenCalledTimes(1)
  })
})
