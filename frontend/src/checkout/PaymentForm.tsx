import { PaymentElement, useElements, useStripe } from '@stripe/react-stripe-js'
import { useRef, useState, type FormEvent } from 'react'
import { useNavigate } from 'react-router'

// Confirms the PaymentIntent on the client. A decline keeps the form: the same PaymentIntent can
// be paid again with another card, so no new order or /pay call is needed.
export function PaymentForm({ orderId }: { orderId: string }) {
  const stripe = useStripe()
  const elements = useElements()
  const navigate = useNavigate()
  const [ready, setReady] = useState(false)
  const [submitting, setSubmitting] = useState(false)
  const [message, setMessage] = useState<string | null>(null)
  // State updates are async, so a fast double-click could pass a state check; the ref cannot.
  const inFlight = useRef(false)

  async function onSubmit(e: FormEvent) {
    e.preventDefault()
    if (!stripe || !elements || inFlight.current) return
    inFlight.current = true
    setSubmitting(true)
    setMessage(null)
    try {
      const { error } = await stripe.confirmPayment({
        elements,
        redirect: 'if_required',
        confirmParams: { return_url: `${window.location.origin}/orders/${orderId}` },
      })
      if (error) {
        setMessage(error.message ?? 'Your payment could not be completed.')
        return
      }
      navigate(`/orders/${orderId}`)
    } catch {
      setMessage('Your payment could not be completed. Please try again.')
    } finally {
      inFlight.current = false
      setSubmitting(false)
    }
  }

  return (
    <form onSubmit={onSubmit}>
      <PaymentElement onReady={() => setReady(true)} />
      {message && (
        <p role="alert" className="error">
          {message}
        </p>
      )}
      <button type="submit" disabled={!stripe || !elements || !ready || submitting}>
        {submitting ? 'Paying…' : 'Pay'}
      </button>
    </form>
  )
}
