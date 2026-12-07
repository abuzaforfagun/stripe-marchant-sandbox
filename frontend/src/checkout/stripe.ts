import { loadStripe, type Stripe } from '@stripe/stripe-js'

// One Stripe.js instance per publishable key (the key comes from the API, not from config).
const cache = new Map<string, Promise<Stripe | null>>()

export function stripeFor(publishableKey: string): Promise<Stripe | null> {
  let p = cache.get(publishableKey)
  if (!p) {
    p = loadStripe(publishableKey)
    cache.set(publishableKey, p)
  }
  return p
}
