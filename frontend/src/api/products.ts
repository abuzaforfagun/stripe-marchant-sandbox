import { request } from './http'
import type { Product } from './types'

export async function listProducts(limit: number, offset: number, signal?: AbortSignal): Promise<Product[]> {
  const res = await request<{ products: Product[] }>(`/products?limit=${limit}&offset=${offset}`, { signal })
  return res.products
}
