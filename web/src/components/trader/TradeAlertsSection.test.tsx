// Trade alerts (owner order 2026-11-28) — the per-trader switch in the
// Telegram dialog. Default ON per trader; one click turns a trader off through
// POST /api/telegram/trade-alerts; TRADE_ALERTS=off in the environment is
// shown, never hidden.

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/react'

const getTradeAlerts = vi.fn()
const setTradeAlert = vi.fn()
vi.mock('../../lib/api', () => ({
  api: {
    getTradeAlerts: (...a: unknown[]) => getTradeAlerts(...a),
    setTradeAlert: (...a: unknown[]) => setTradeAlert(...a),
  },
}))
vi.mock('sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

import { TradeAlertsSection } from './TelegramConfigModal'

beforeEach(() => {
  getTradeAlerts.mockReset()
  setTradeAlert.mockReset()
})

describe('TradeAlertsSection', () => {
  it('lists every trader with its switch and turns one off', async () => {
    getTradeAlerts.mockResolvedValue({
      env_enabled: true,
      env_var: 'TRADE_ALERTS',
      traders: [
        { trader_id: 't-hoang', name: 'hoang', enabled: true },
        { trader_id: 't-12345', name: '12345', enabled: false },
      ],
    })
    setTradeAlert.mockResolvedValue(undefined)
    render(<TradeAlertsSection language="en" />)
    const on = await screen.findByRole('switch', { name: /hoang/ })
    const off = screen.getByRole('switch', { name: /12345/ })
    expect(on).toHaveAttribute('aria-checked', 'true')
    expect(off).toHaveAttribute('aria-checked', 'false')
    expect(screen.queryByTestId('trade-alerts-env-off')).toBeNull()
    fireEvent.click(on)
    await waitFor(() =>
      expect(setTradeAlert).toHaveBeenCalledWith('t-hoang', false)
    )
    await waitFor(() => expect(on).toHaveAttribute('aria-checked', 'false'))
  })

  it('says so when TRADE_ALERTS=off turns every trader off', async () => {
    getTradeAlerts.mockResolvedValue({
      env_enabled: false,
      env_var: 'TRADE_ALERTS',
      traders: [{ trader_id: 't1', name: 'hoang', enabled: true }],
    })
    render(<TradeAlertsSection language="en" />)
    expect(await screen.findByTestId('trade-alerts-env-off')).toHaveTextContent(
      'TRADE_ALERTS=off'
    )
  })

  it('keeps the old state when the save fails', async () => {
    getTradeAlerts.mockResolvedValue({
      env_enabled: true,
      env_var: 'TRADE_ALERTS',
      traders: [{ trader_id: 't1', name: 'hoang', enabled: true }],
    })
    setTradeAlert.mockRejectedValue(new Error('500'))
    render(<TradeAlertsSection language="en" />)
    const sw = await screen.findByRole('switch', { name: /hoang/ })
    fireEvent.click(sw)
    await waitFor(() => expect(setTradeAlert).toHaveBeenCalled())
    expect(sw).toHaveAttribute('aria-checked', 'true')
  })
})
