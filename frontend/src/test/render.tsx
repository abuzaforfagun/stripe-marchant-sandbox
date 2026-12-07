import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render } from '@testing-library/react'
import { StrictMode, type ReactNode } from 'react'
import { MemoryRouter } from 'react-router'
import { CartProvider } from '../cart/CartProvider'

export function newQueryClient() {
  return new QueryClient({ defaultOptions: { queries: { retry: false } } })
}

// Renders like main.tsx does (StrictMode included), with a memory router at `route`.
export function renderApp(ui: ReactNode, route = '/') {
  const client = newQueryClient()
  return render(
    <StrictMode>
      <QueryClientProvider client={client}>
        <CartProvider>
          <MemoryRouter initialEntries={[route]}>{ui}</MemoryRouter>
        </CartProvider>
      </QueryClientProvider>
    </StrictMode>,
  )
}
