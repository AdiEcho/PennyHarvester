import { describe, expect, it } from 'vitest'
import type { Settings } from '@/types'
import { toDraft, toPayload } from './settings-draft'
import { validate } from './settings-validation'

const baseSettings: Settings = {
  min_price: 0.95,
  max_price: 0.99,
  max_days: 30,
  min_liquidity: 10000,
  order_size: 100,
  max_position: 250,
  max_exposure: 1000,
  max_event_exposure: 500,
  scan_interval_seconds: 60,
  slippage_bps: 20,
  fee_bps: 15,
  default_category: 'non_sports',
  sports_policy: 'exclude_games',
  short_tick_policy: 'exclude_intraday',
  max_price_change_24h: 0.1,
  entry_window_minutes: 20,
  sports_entry_window_minutes: 5,
  crypto_entry_window_seconds: 60,
  stop_loss_enabled: false,
  stop_loss_ratio: 0.7,
  max_price_drift_bps: 50,
  min_net_yield_bps: 50,
  max_spread_bps: 300,
  max_consecutive_losses: 3,
  max_daily_loss: 0,
  crypto_min_confidence: 0.5,
  venues: {
    polymarket: { enabled: true, min_liquidity: 0, order_size: 0, max_position: 0, max_exposure: 0, fee_bps: 0 },
    predictfun: { enabled: false, min_liquidity: 0, order_size: 0, max_position: 0, max_exposure: 0, fee_bps: 0 },
  },
}

describe('settings draft and profitability guard validation', () => {
  it('round-trips new slippage, spread, short-tick, and circuit-breaker fields', () => {
    const draft = toDraft(baseSettings)
    expect(validate(draft)).toEqual({})

    draft.shared.min_net_yield_bps = '80'
    draft.shared.max_spread_bps = '250'
    draft.shared.short_tick_policy = 'exclude_all'
    draft.shared.max_consecutive_losses = '2'
    draft.shared.max_daily_loss = '25'
    expect(validate(draft)).toEqual({})

    const payload = toPayload(baseSettings, draft)
    expect(payload.min_net_yield_bps).toBe(80)
    expect(payload.max_spread_bps).toBe(250)
    expect(payload.short_tick_policy).toBe('exclude_all')
    expect(payload.max_consecutive_losses).toBe(2)
    expect(payload.max_daily_loss).toBe(25)
  })

  it('rejects out-of-range net-yield, spread, short-tick, and circuit-breaker inputs', () => {
    const draft = toDraft(baseSettings)
    draft.shared.min_net_yield_bps = '6000'
    draft.shared.max_spread_bps = '-1'
    draft.shared.short_tick_policy = 'invalid_policy'
    draft.shared.max_consecutive_losses = '1.5'
    draft.shared.max_daily_loss = '-10'

    const errors = validate(draft)
    expect(errors.min_net_yield_bps).toBeTruthy()
    expect(errors.max_spread_bps).toBeTruthy()
    expect(errors.short_tick_policy).toBeTruthy()
    expect(errors.max_consecutive_losses).toBeTruthy()
    expect(errors.max_daily_loss).toBeTruthy()
  })
})
