// Build-time config. Neither value is a secret: the Stripe publishable key comes from the API.
export const API_URL = (import.meta.env.VITE_API_URL ?? 'http://localhost:8081').replace(/\/+$/, '')
export const CUSTOMER_ID = import.meta.env.VITE_CUSTOMER_ID ?? 'demo-customer'
