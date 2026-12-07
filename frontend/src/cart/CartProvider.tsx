import { useCallback, useEffect, useMemo, useState, type ReactNode } from 'react'
import type { Product } from '../api/types'
import { addProduct, loadCart, saveCart, setQuantity as setQty } from './cart'
import { CartContext, type CartState } from './context'

export function CartProvider({ children }: { children: ReactNode }) {
  const [items, setItems] = useState(loadCart)

  useEffect(() => saveCart(items), [items])

  const add = useCallback((p: Product) => setItems((cur) => addProduct(cur, p)), [])
  const setQuantity = useCallback((id: string, q: number) => setItems((cur) => setQty(cur, id, q)), [])
  const clear = useCallback(() => setItems([]), [])

  const value = useMemo<CartState>(() => ({ items, add, setQuantity, clear }), [items, add, setQuantity, clear])
  return <CartContext value={value}>{children}</CartContext>
}
