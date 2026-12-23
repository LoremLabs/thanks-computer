// A tenant this session may not open must say so, and must not leave the
// page stuck on the archive once the user switches to one it may.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/svelte'
import TracesList from './TracesList.svelte'
import { store } from '../lib/store.svelte'

function resp(status: number, body?: unknown): Response {
    return {
        ok: status >= 200 && status < 300,
        status,
        statusText: '',
        headers: new Headers(),
        json: async () => {
            if (body === undefined) throw new Error('not json')
            return body
        },
    } as Response
}

let urls: string[] = []

beforeEach(() => {
    urls = []
    store.state.selectedStack = ''
    vi.stubGlobal(
        'fetch',
        vi.fn(async (url: string, init?: RequestInit) => {
            urls.push(url)
            if (url.includes('/tenants/refused/')) return resp(404, { error: 'tenant_not_found' })
            if (url.includes('/tenants/archived/')) {
                return url.includes('/stream') ? resp(404) : resp(200, { traces: [], total: 0 })
            }
            // A live tenant: hold the long-poll open until it is aborted.
            return new Promise<Response>((_, reject) => {
                init?.signal?.addEventListener('abort', () => reject(new Error('aborted')))
            })
        })
    )
})

afterEach(() => {
    vi.unstubAllGlobals()
})

describe('TracesList', () => {
    it('shows a refused tenant as an error, not an empty archive', async () => {
        store.state.currentTenant = 'refused'
        render(TracesList, { onSelectTrace: () => {} })
        expect(await screen.findByText(/cannot open that tenant/)).toBeInTheDocument()
        expect(urls.some((u) => u.includes('requests.json'))).toBe(false)
    })

    it('tries the live stream again after a switch from an archive-only tenant', async () => {
        store.state.currentTenant = 'archived'
        render(TracesList, { onSelectTrace: () => {} })
        await waitFor(() => expect(urls.some((u) => u.includes('requests.json'))).toBe(true))
        store.state.currentTenant = 'live'
        await waitFor(() =>
            expect(urls.some((u) => u.includes('/tenants/live/traces/stream'))).toBe(true)
        )
        expect(screen.getByText('live stream.')).toBeInTheDocument()
    })
})
