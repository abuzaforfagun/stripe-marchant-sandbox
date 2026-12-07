import { createContext, useContext } from 'react'
import type { Product } from '../api/types'
import type { CartItem } from './cart'

export interface CartState {
  items: CartItem[]
  add: (p: Product) => void
  setQuantity: (productId: string, quantity: number) => void
  clear: () => void
}

export const CartContext = createContext<CartState | null>(null)

export function useCart(): CartState {
  const c = useContext(CartContext)
  if (!c) throw new Error('useCart must be used inside <CartProvider>')
  return c
}
