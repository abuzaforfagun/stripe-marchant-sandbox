import { Link, Route, Routes } from 'react-router'
import { useCart } from './cart/context'
import { CheckoutPage } from './checkout/CheckoutPage'
import { OrderPage } from './orders/OrderPage'
import { ProductsPage } from './products/ProductsPage'

export function App() {
  const { items } = useCart()
  const count = items.reduce((n, i) => n + i.quantity, 0)
  return (
    <>
      <header>
        <Link to="/">Marchent sandbox</Link>
        <Link to="/checkout">Checkout ({count})</Link>
      </header>
      <main>
        <Routes>
          <Route path="/" element={<ProductsPage />} />
          <Route path="/checkout" element={<CheckoutPage />} />
          <Route path="/orders/:id" element={<OrderPage />} />
          <Route path="*" element={<p>Page not found.</p>} />
        </Routes>
      </main>
    </>
  )
}
