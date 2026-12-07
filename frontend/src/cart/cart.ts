import type { Product } from '../api/types'

// name, price_amount and currency are kept for display only. Only product_id and quantity are
// ever sent; the server prices the order.
export interface CartItem {
  product_id: string
  name: string
  price_amount: number
  currency: string
  quantity: number
}

export const MAX_QUANTITY = 99
const STORAGE_KEY = 'cart'

export function addProduct(items: CartItem[], p: Product): CartItem[] {
  const existing = items.find((i) => i.product_id === p.id)
  if (existing) return setQuantity(items, p.id, existing.quantity + 1)
  return [...items, { product_id: p.id, name: p.name, price_amount: p.price_amount, currency: p.currency, quantity: 1 }]
}

export function setQuantity(items: CartItem[], productId: string, quantity: number): CartItem[] {
  if (!Number.isInteger(quantity) || quantity < 1) return items.filter((i) => i.product_id !== productId)
  const q = Math.min(quantity, MAX_QUANTITY)
  return items.map((i) => (i.product_id === productId ? { ...i, quantity: q } : i))
}

// What POST /orders sends: ids and quantities only, sorted by product id. The server hashes the
// raw body for its Idempotency-Key check, so equal carts must give byte-equal bodies.
export function orderItems(items: CartItem[]): { product_id: string; quantity: number }[] {
  return items
    .map((i) => ({ product_id: i.product_id, quantity: i.quantity }))
    .sort((a, b) => (a.product_id < b.product_id ? -1 : a.product_id > b.product_id ? 1 : 0))
}

// A stable identity for what is being bought: same products and quantities, same key.
export function cartKey(items: CartItem[]): string {
  return orderItems(items)
    .map((i) => `${i.product_id}:${i.quantity}`)
    .join(',')
}

export function loadCart(): CartItem[] {
  try {
    const raw = localStorage.getItem(STORAGE_KEY)
    const parsed: unknown = raw ? JSON.parse(raw) : []
    return Array.isArray(parsed) ? (parsed as CartItem[]) : []
  } catch {
    return []
  }
}

export function saveCart(items: CartItem[]): void {
  localStorage.setItem(STORAGE_KEY, JSON.stringify(items))
}
