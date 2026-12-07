import { describe, expect, it } from 'vitest'
import { cartItem, PRODUCT_A, PRODUCT_B } from '../test/fixtures'
import { addProduct, cartKey, MAX_QUANTITY, orderItems, setQuantity } from './cart'

describe('cart', () => {
  it('keys the cart by products and quantities, not by order', () => {
    const a = cartItem({ product_id: PRODUCT_A })
    const b = cartItem({ product_id: PRODUCT_B, quantity: 2 })
    expect(cartKey([a, b])).toBe(cartKey([b, a]))
    expect(cartKey([a, b])).not.toBe(cartKey([a, { ...b, quantity: 3 }]))
  })

  it('sends the same body for the same cart in any order', () => {
    const a = cartItem({ product_id: PRODUCT_A })
    const b = cartItem({ product_id: PRODUCT_B, quantity: 2 })
    expect(JSON.stringify(orderItems([b, a]))).toBe(JSON.stringify(orderItems([a, b])))
    expect(orderItems([b, a])).toEqual([
      { product_id: PRODUCT_A, quantity: 1 },
      { product_id: PRODUCT_B, quantity: 2 },
    ])
  })

  it('adds a product twice as quantity 2', () => {
    const p = { id: PRODUCT_A, name: 'Mug', price_amount: 1000, currency: 'usd' }
    expect(addProduct(addProduct([], p), p)).toEqual([cartItem({ quantity: 2 })])
  })

  it('removes on zero or invalid quantity and caps large ones', () => {
    const items = [cartItem()]
    expect(setQuantity(items, PRODUCT_A, 0)).toEqual([])
    expect(setQuantity(items, PRODUCT_A, NaN)).toEqual([])
    expect(setQuantity(items, PRODUCT_A, 1000)[0].quantity).toBe(MAX_QUANTITY)
  })
})
