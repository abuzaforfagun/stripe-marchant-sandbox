import { defineConfig, devices } from '@playwright/test'

// End-to-end tests (plans/11b): the real stack from docker-compose.yml plus Stripe test mode.
// One worker, in order: the tests share one database and one Stripe account.
export default defineConfig({
  testDir: './e2e',
  outputDir: './test-results',
  workers: 1,
  fullyParallel: false,
  timeout: 150_000,
  expect: { timeout: 15_000 },
  retries: process.env.CI ? 1 : 0,
  reporter: process.env.CI
    ? [['list'], ['html', { open: 'never' }], ['json', { outputFile: 'e2e-results.json' }]]
    : 'list',
  use: {
    baseURL: process.env.E2E_BASE_URL ?? 'http://localhost:5173',
    ...devices['Desktop Chrome'],
    video: 'on',
    // No traces or HAR: they would capture the PaymentIntent client secret.
    trace: process.env.E2E_TRACE ? 'on' : 'off',
  },
  projects: [{ name: 'chromium' }],
})
