import { describe, expect, it } from 'vitest'
import { formatMoney } from './money'

describe('formatMoney', () => {
  it('formats two-decimal currencies from minor units', () => {
    expect(formatMoney(1234, 'usd', 'en-US')).toBe('$12.34')
  })

  it('formats zero-decimal currencies without dividing', () => {
    expect(formatMoney(500, 'jpy', 'en-US')).toBe('¥500')
  })
})
