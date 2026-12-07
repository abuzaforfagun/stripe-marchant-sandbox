import { QueryClientProvider } from '@tanstack/react-query'
import { act, renderHook, waitFor } from '@testing-library/react'
import { http, HttpResponse } from 'msw'
import type { ReactNode } from 'react'
import { describe, expect, it } from 'vitest'
import type { OrderStatus } from '../api/types'
import { api, ORDER_ID, orderView } from '../test/fixtures'
import { newQueryClient } from '../test/render'
import { server } from '../test/server'
import { useOrderPolling } from './useOrderPolling'

const fast = { intervalMs: 10, timeoutMs: 300 }

function wrapper({ children }: { children: ReactNode }) {
  return <QueryClientProvider client={newQueryClient()}>{children}</QueryClientProvider>
}

// Serves `statuses` in turn (the last one repeats) and counts requests.
function serveStatuses(statuses: OrderStatus[]) {
  const seen = { count: 0 }
  server.use(
    http.get(api(`/orders/${ORDER_ID}`), () => {
      const status = statuses[Math.min(seen.count, statuses.length - 1)]
      seen.count++
      return HttpResponse.json(orderView({ status }))
    }),
  )
  return seen
}

const pause = (ms: number) => act(() => new Promise((r) => setTimeout(r, ms)))

describe('useOrderPolling', () => {
  it('keeps polling through a webhook delay and stops once the order is paid', async () => {
    const seen = serveStatuses(['awaiting_payment', 'awaiting_payment', 'paid'])
    const { result } = renderHook(() => useOrderPolling(ORDER_ID, fast), { wrapper })

    await waitFor(() => expect(result.current.order?.status).toBe('paid'))
    expect(result.current.final).toBe(true)
    const after = seen.count
    await pause(80)
    expect(seen.count).toBe(after)
  })

  it.each<OrderStatus>(['paid', 'partially_refunded', 'refunded', 'cancelled', 'expired'])(
    'stops on final status %s',
    async (status) => {
      const seen = serveStatuses([status])
      const { result } = renderHook(() => useOrderPolling(ORDER_ID, fast), { wrapper })
      await waitFor(() => expect(result.current.final).toBe(true))
      await pause(60)
      expect(seen.count).toBe(1)
    },
  )

  it('times out with the order still unpaid, stops polling, and starts again on refresh', async () => {
    const seen = serveStatuses(['awaiting_payment'])
    const { result } = renderHook(() => useOrderPolling(ORDER_ID, { intervalMs: 10, timeoutMs: 100 }), { wrapper })

    await waitFor(() => expect(result.current.timedOut).toBe(true))
    expect(result.current.final).toBe(false)
    await pause(30) // let a fetch that was already in flight land
    const stopped = seen.count
    await pause(80)
    expect(seen.count).toBe(stopped)

    act(() => result.current.refresh())
    expect(result.current.timedOut).toBe(false)
    await waitFor(() => expect(seen.count).toBeGreaterThan(stopped + 1))
  })

  it('reports 404 without polling', async () => {
    let count = 0
    server.use(
      http.get(api(`/orders/${ORDER_ID}`), () => {
        count++
        return HttpResponse.json({ status: 404, detail: 'order not found' }, { status: 404 })
      }),
    )
    const { result } = renderHook(() => useOrderPolling(ORDER_ID, fast), { wrapper })
    await waitFor(() => expect(result.current.error).toMatchObject({ status: 404 }))
    await pause(60)
    expect(count).toBe(1)
  })
})
