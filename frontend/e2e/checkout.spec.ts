import { expect, test } from '@playwright/test'
import { fulfilmentsFor, orderIdFromUrl, ordersCreatedSince, paymentsFor } from './db'
import { checkoutTotal, startCheckout } from './shop'
import { CARDS, completeThreeDS, expectPaymentFormReady, fillCard } from './stripe'

// Order matters a little: they share one database. Each test starts with an empty cart because
// Playwright gives every test a fresh browser context (new localStorage).

const WEBHOOK_WAIT = { timeout: 90_000 }

test('pays with a test card and the webhook marks the order paid and fulfilled', async ({ page }) => {
  await startCheckout(page)
  await fillCard(page, CARDS.success)
  await page.getByRole('button', { name: 'Pay' }).click()

  await expect(page).toHaveURL(/\/orders\/[0-9a-f-]{36}/)
  await expect(page.getByText('Payment received. Thank you!')).toBeVisible(WEBHOOK_WAIT)
  await expect(page.getByTestId('order-status')).toHaveText('paid')

  const orderId = orderIdFromUrl(page.url())
  await expect.poll(() => fulfilmentsFor(orderId), { timeout: 30_000 }).toBe(1)
})

test('a decline shows its message and the same order is paid with the next card', async ({ page }) => {
  const since = new Date()
  await startCheckout(page)
  await fillCard(page, CARDS.decline)
  await page.getByRole('button', { name: 'Pay' }).click()
  await expect(page.getByRole('alert')).toContainText(/declined/i)
  await expect(page).toHaveURL(/\/checkout/)

  await fillCard(page, CARDS.success)
  await page.getByRole('button', { name: 'Pay' }).click()
  await expect(page.getByText('Payment received. Thank you!')).toBeVisible(WEBHOOK_WAIT)

  const orderId = orderIdFromUrl(page.url())
  expect(ordersCreatedSince(since)).toBe(1)
  expect(paymentsFor(orderId)).toBe(1)
})

test('3D Secure is completed and the order ends paid', async ({ page }) => {
  await startCheckout(page)
  await fillCard(page, CARDS.threeDS)
  await page.getByRole('button', { name: 'Pay' }).click()
  await completeThreeDS(page)

  await expect(page).toHaveURL(/\/orders\/[0-9a-f-]{36}/, { timeout: 60_000 })
  await expect(page.getByText('Payment received. Thank you!')).toBeVisible(WEBHOOK_WAIT)
})

test('double-clicking Pay makes one order and one payment', async ({ page }) => {
  const since = new Date()
  await startCheckout(page)
  await fillCard(page, CARDS.success)
  await page.getByRole('button', { name: 'Pay' }).dblclick()

  await expect(page.getByText('Payment received. Thank you!')).toBeVisible(WEBHOOK_WAIT)
  const orderId = orderIdFromUrl(page.url())
  expect(ordersCreatedSince(since)).toBe(1)
  expect(paymentsFor(orderId)).toBe(1)
})

test('reloading checkout before paying keeps the same order', async ({ page }) => {
  const since = new Date()
  await startCheckout(page)
  expect(ordersCreatedSince(since)).toBe(1)

  await page.reload()
  await expectPaymentFormReady(page)
  expect(ordersCreatedSince(since)).toBe(1)

  await fillCard(page, CARDS.success)
  await page.getByRole('button', { name: 'Pay' }).click()
  await expect(page.getByText('Payment received. Thank you!')).toBeVisible(WEBHOOK_WAIT)
  expect(paymentsFor(orderIdFromUrl(page.url()))).toBe(1)
})

test('the total on checkout is the one on the order page', async ({ page }) => {
  await startCheckout(page)
  const total = await checkoutTotal(page)
  expect(total).not.toBe('')
  await fillCard(page, CARDS.success)
  await page.getByRole('button', { name: 'Pay' }).click()

  await expect(page.getByText('Payment received. Thank you!')).toBeVisible(WEBHOOK_WAIT)
  await expect(page.locator('dd', { hasText: total }).first()).toBeVisible()
})
