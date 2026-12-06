// REAL ACCOUNT (2026-11-29): one owner-confirmed real NT8 account per trader.
// A non-SIM row carries a red REAL badge; picking it opens a dialog whose
// confirm button stays disabled until the account name is typed EXACTLY, and
// only then is the typed name sent (confirm_real_account). A SIM pick sends no
// confirmation. A confirmed real account shows "Stop real entries".

import { beforeEach, describe, expect, it, vi } from 'vitest'
import {
  fireEvent,
  render as rtlRender,
  screen,
  waitFor,
} from '@testing-library/react'
import type { ReactElement } from 'react'
import { SWRConfig } from 'swr'
import { AccountSelector } from './AccountSelector'

// A fresh SWR cache per render: the accounts key is the same in every test.
function render(ui: ReactElement) {
  return rtlRender(
    <SWRConfig value={{ provider: () => new Map(), dedupingInterval: 0 }}>
      {ui}
    </SWRConfig>
  )
}

const mocks = vi.hoisted(() => ({
  getAccounts: vi.fn(),
  selectAccount: vi.fn(),
  stopRealEntries: vi.fn(),
}))
vi.mock('../../lib/api', () => ({
  api: {
    getAccounts: mocks.getAccounts,
    selectAccount: mocks.selectAccount,
    stopRealEntries: mocks.stopRealEntries,
  },
}))
vi.mock('../../lib/notify', () => ({
  notify: { success: vi.fn(), error: vi.fn() },
}))

function accounts(extra: Record<string, unknown> = {}) {
  return {
    current: 'Sim101',
    selected: 'Sim101',
    real_accounts_on: true,
    accounts: [
      { name: 'Sim101', is_sim: true, is_current: true },
      { name: 'LTE05060792090002', is_sim: false, is_current: false },
    ],
    ...extra,
  }
}

async function openMenu() {
  render(<AccountSelector traderId="t1" />)
  await waitFor(() => expect(screen.getByText(/Account:/)).toBeTruthy())
  fireEvent.click(screen.getByText(/Account:/).closest('button')!)
  await waitFor(() =>
    expect(screen.getByText('LTE05060792090002')).toBeTruthy()
  )
}

beforeEach(() => {
  vi.clearAllMocks()
  mocks.getAccounts.mockResolvedValue(accounts())
  mocks.selectAccount.mockResolvedValue({ message: 'ok' })
  mocks.stopRealEntries.mockResolvedValue({ message: 'ok' })
})

describe('AccountSelector — real account', () => {
  it('a non-SIM row carries a red REAL badge and is selectable when real accounts are on', async () => {
    await openMenu()
    const badge = screen.getByTestId('real-badge-LTE05060792090002')
    expect(badge.textContent).toBe('REAL')
    expect(badge.className).toMatch(/red/)
    const row = screen.getByText('LTE05060792090002').closest('button')!
    expect(row).toHaveProperty('disabled', false)
  })

  it('real accounts off on the bot: the real row stays disabled and says why', async () => {
    mocks.getAccounts.mockResolvedValue(accounts({ real_accounts_on: false }))
    await openMenu()
    const row = screen.getByText('LTE05060792090002').closest('button')!
    expect(row).toHaveProperty('disabled', true)
    expect(row.getAttribute('title')).toMatch(/VL_REAL_ACCOUNTS/)
  })

  it('confirm stays disabled until the name is typed exactly, then sends it', async () => {
    await openMenu()
    fireEvent.click(screen.getByText('LTE05060792090002').closest('button')!)
    const dialog = await screen.findByRole('dialog')
    expect(dialog.textContent).toMatch(/real money/i)
    const input = screen.getByLabelText(/type the account name/i)
    const confirm = screen.getByRole('button', { name: /trade real account/i })
    expect(confirm).toHaveProperty('disabled', true)
    for (const wrong of [
      'lte05060792090002',
      'LTE0506079209000',
      'LTE05060792090002 ',
      'Sim101',
    ]) {
      fireEvent.change(input, { target: { value: wrong } })
      expect(confirm).toHaveProperty('disabled', true)
    }
    fireEvent.click(confirm)
    expect(mocks.selectAccount).not.toHaveBeenCalled()
    fireEvent.change(input, { target: { value: 'LTE05060792090002' } })
    expect(confirm).toHaveProperty('disabled', false)
    fireEvent.click(confirm)
    await waitFor(() =>
      expect(mocks.selectAccount).toHaveBeenCalledWith(
        't1',
        'LTE05060792090002',
        'LTE05060792090002'
      )
    )
  })

  it('cancel closes the dialog and sends nothing', async () => {
    await openMenu()
    fireEvent.click(screen.getByText('LTE05060792090002').closest('button')!)
    await screen.findByRole('dialog')
    fireEvent.click(screen.getByRole('button', { name: /cancel/i }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(mocks.selectAccount).not.toHaveBeenCalled()
  })

  it('a SIM pick sends no confirmation', async () => {
    mocks.getAccounts.mockResolvedValue(
      accounts({
        selected: 'LTE05060792090002',
        accounts: [
          { name: 'Sim101', is_sim: true, is_current: false },
          { name: 'LTE05060792090002', is_sim: false, is_current: true },
        ],
      })
    )
    render(<AccountSelector traderId="t1" />)
    await waitFor(() => expect(screen.getByText(/Account:/)).toBeTruthy())
    fireEvent.click(screen.getByText(/Account:/).closest('button')!)
    // 'Sim101' also appears in the masquerade banner (current != selected): click the menu row.
    await waitFor(() =>
      expect(screen.getAllByText('Sim101').length).toBeGreaterThan(1)
    )
    const row = screen
      .getAllByText('Sim101')
      .find((e) => e.className.includes('flex-1'))!
    fireEvent.click(row.closest('button')!)
    await waitFor(() =>
      expect(mocks.selectAccount).toHaveBeenCalledWith('t1', 'Sim101')
    )
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('a confirmed real account shows "Stop real entries", which calls the stop route', async () => {
    mocks.getAccounts.mockResolvedValue(
      accounts({
        selected: 'LTE05060792090002',
        real: { account: 'LTE05060792090002', state: 'confirmed' },
      })
    )
    render(<AccountSelector traderId="t1" isRunning />)
    const stop = await screen.findByRole('button', {
      name: /stop real entries/i,
    })
    expect(stop).toHaveProperty('disabled', false) // works while running
    fireEvent.click(stop)
    await waitFor(() =>
      expect(mocks.stopRealEntries).toHaveBeenCalledWith('t1')
    )
  })

  it('exits only: no stop button, an exits-only notice instead', async () => {
    mocks.getAccounts.mockResolvedValue(
      accounts({
        selected: 'LTE05060792090002',
        real: { account: 'LTE05060792090002', state: 'exits_only' },
      })
    )
    render(<AccountSelector traderId="t1" />)
    await waitFor(() => expect(screen.getByText(/exits only/i)).toBeTruthy())
    expect(
      screen.queryByRole('button', { name: /stop real entries/i })
    ).toBeNull()
  })
})
