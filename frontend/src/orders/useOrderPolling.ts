import { useQuery } from '@tanstack/react-query'
import { useCallback, useEffect, useState } from 'react'
import { ApiError } from '../api/http'
import { getOrder } from '../api/orders'
import { FINAL_ORDER_STATUSES } from '../api/types'

export interface PollingOptions {
  intervalMs?: number
  timeoutMs?: number
}

// Polls GET /orders/{id} until the order reaches a final status or the timeout passes. The webhook
// that marks an order paid can arrive seconds after the client-side confirm; that is normal.
export function useOrderPolling(id: string, { intervalMs = 1500, timeoutMs = 60_000 }: PollingOptions = {}) {
  const [timedOut, setTimedOut] = useState(false)
  const [round, setRound] = useState(0)

  const query = useQuery({
    queryKey: ['order', id],
    queryFn: ({ signal }) => getOrder(id, signal),
    retry: (count, err) => !(err instanceof ApiError && err.status === 404) && count < 3,
    refetchInterval: (q) => {
      const status = q.state.data?.status
      if (status && FINAL_ORDER_STATUSES.has(status)) return false
      if (q.state.error instanceof ApiError && q.state.error.status === 404) return false
      return timedOut ? false : intervalMs
    },
  })

  const status = query.data?.status
  const final = status !== undefined && FINAL_ORDER_STATUSES.has(status)

  useEffect(() => {
    if (final || timedOut) return
    const t = setTimeout(() => setTimedOut(true), timeoutMs)
    return () => clearTimeout(t)
  }, [final, timedOut, timeoutMs, round])

  const { refetch } = query
  const refresh = useCallback(() => {
    setTimedOut(false)
    setRound((r) => r + 1)
    void refetch()
  }, [refetch])

  return {
    order: query.data,
    error: query.error,
    final,
    timedOut: timedOut && !final,
    refresh,
  }
}
