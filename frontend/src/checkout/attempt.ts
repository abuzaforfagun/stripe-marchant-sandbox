// One checkout attempt = one cart content. Its two Idempotency-Keys (one per POST) and the order
// it created live in localStorage, next to the cart, so a retry, double-click, reload or second
// tab replays the same order and the same PaymentIntent instead of making new ones. A different
// cart gets fresh keys. Only keys and the order id are stored, never the client secret.

export interface Attempt {
  cartKey: string
  orderKey: string
  payKey: string
  orderId: string | null
}

const STORAGE_KEY = 'checkout-attempt'

function load(): Attempt | null {
  try {
    const raw = localStorage.getItem(STORAGE_KEY)
    return raw ? (JSON.parse(raw) as Attempt) : null
  } catch {
    return null
  }
}

export function saveAttempt(a: Attempt): void {
  localStorage.setItem(STORAGE_KEY, JSON.stringify(a))
}

// Returns the stored attempt for this cart, or starts a new one (dropping any other cart's keys).
export function attemptFor(cartKey: string): Attempt {
  const cur = load()
  if (cur && cur.cartKey === cartKey) return cur
  const a: Attempt = { cartKey, orderKey: crypto.randomUUID(), payKey: crypto.randomUUID(), orderId: null }
  saveAttempt(a)
  return a
}

// A new /pay key, for when the API says the PaymentIntent behind the old one was replaced.
export function rotatePayKey(a: Attempt): Attempt {
  const next = { ...a, payKey: crypto.randomUUID() }
  saveAttempt(next)
  return next
}

export function currentAttempt(): Attempt | null {
  return load()
}

export function clearAttempt(): void {
  localStorage.removeItem(STORAGE_KEY)
}
