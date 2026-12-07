import { API_URL } from '../config'

// An RFC 7807 problem from the API, or a stand-in for a network failure (status 0).
export class ApiError extends Error {
  readonly status: number
  readonly detail: string
  readonly retryAfterSeconds: number | null

  constructor(status: number, detail: string, retryAfterSeconds: number | null = null) {
    super(detail || `request failed with status ${status}`)
    this.name = 'ApiError'
    this.status = status
    this.detail = detail
    this.retryAfterSeconds = retryAfterSeconds
  }
}

interface Problem {
  title?: string
  status?: number
  detail?: string
}

export interface RequestOptions {
  method?: 'GET' | 'POST'
  body?: unknown
  idempotencyKey?: string
  signal?: AbortSignal
}

export async function request<T>(path: string, opts: RequestOptions = {}): Promise<T> {
  const headers: Record<string, string> = { Accept: 'application/json' }
  if (opts.body !== undefined) headers['Content-Type'] = 'application/json'
  if (opts.idempotencyKey) headers['Idempotency-Key'] = opts.idempotencyKey

  let res: Response
  try {
    res = await fetch(API_URL + path, {
      method: opts.method ?? 'GET',
      headers,
      body: opts.body === undefined ? undefined : JSON.stringify(opts.body),
      signal: opts.signal,
    })
  } catch (err) {
    if (err instanceof DOMException && err.name === 'AbortError') throw err
    throw new ApiError(0, 'the API could not be reached')
  }

  if (res.ok) return (await res.json()) as T

  let problem: Problem = {}
  try {
    problem = (await res.json()) as Problem
  } catch {
    // not JSON: keep the status only
  }
  const retryAfter = Number(res.headers.get('Retry-After'))
  throw new ApiError(
    res.status,
    problem.detail || problem.title || res.statusText,
    Number.isFinite(retryAfter) && retryAfter > 0 ? retryAfter : null,
  )
}
