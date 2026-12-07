import { expect, type FrameLocator, type Page } from '@playwright/test'

// Everything that knows Stripe's markup lives here, so a Stripe change is fixed in one place.

export const CARDS = {
  success: '4242424242424242',
  decline: '4000000000000002',
  threeDS: '4000002500003155',
} as const

function paymentFrame(page: Page): FrameLocator {
  return page.frameLocator('iframe[title="Secure payment input frame"]').first()
}

export async function fillCard(page: Page, number: string): Promise<void> {
  const frame = paymentFrame(page)
  const cardNumber = frame.getByPlaceholder('1234 1234 1234 1234')
  // The element lists several payment methods; the card fields appear once "Card" is opened.
  if (!(await cardNumber.isVisible())) await frame.getByRole('button', { name: 'Card' }).click()
  await cardNumber.fill(number)
  await frame.getByPlaceholder('MM / YY').fill('12 / 34')
  await frame.getByPlaceholder('CVC').fill('123')
  const zip = frame.getByPlaceholder('12345')
  if (await zip.isVisible().catch(() => false)) await zip.fill('12345')
}

// The test-mode 3D Secure page is an iframe inside Stripe's challenge iframe. Its script takes a
// moment to attach, and an early click does nothing, so click again until the challenge is gone.
export async function completeThreeDS(page: Page): Promise<void> {
  const challengeFrame = page.locator('iframe[src*="three-ds-2-challenge"]')
  const complete = page
    .frameLocator('iframe[src*="three-ds-2-challenge"]')
    .frameLocator('iframe[name="stripe-challenge-frame"]')
    .getByRole('button', { name: 'Complete' })
  await complete.waitFor({ timeout: 30_000 })
  await expect(async () => {
    if ((await challengeFrame.count()) === 0) return
    await complete.click({ timeout: 3_000 })
    await expect(challengeFrame).toHaveCount(0, { timeout: 5_000 })
  }).toPass({ timeout: 45_000 })
}

export async function expectPaymentFormReady(page: Page): Promise<void> {
  await expect(paymentFrame(page).getByRole('button', { name: 'Card' })).toBeVisible({ timeout: 30_000 })
  await expect(page.getByRole('button', { name: 'Pay' })).toBeEnabled()
}
