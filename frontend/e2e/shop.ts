import { expect, type Page } from '@playwright/test'
import { expectPaymentFormReady } from './stripe'

// Adds the first product to the cart and opens checkout with the payment form ready.
export async function startCheckout(page: Page): Promise<void> {
  await page.goto('/')
  await page.getByRole('button', { name: 'Add' }).first().click()
  await page.getByRole('link', { name: 'Checkout', exact: true }).click()
  await expect(page.getByText(/Total:/)).toBeVisible()
  await expectPaymentFormReady(page)
}

export async function checkoutTotal(page: Page): Promise<string> {
  return (await page.locator('.total strong').innerText()).trim()
}
