import { useCallback, useEffect, useState } from 'react'
import ReactDOM from 'react-dom'
import useSWR from 'swr'
import { api } from '../../lib/api'
import { notify } from '../../lib/notify'
import { ChevronDown, Check } from 'lucide-react'
import { cn } from '../../lib/cn'
import type { AccountsResponse } from '../../types'

interface AccountSelectorProps {
  traderId: string
  onAccountChanged?: () => void
  /** REL18-C: the dropdown is disabled while the trader runs — the account
   *  cannot change until the trader is stopped. */
  isRunning?: boolean
}

/**
 * AccountSelector - Displays all accounts in a dropdown
 * SIM accounts are selectable. A non-SIM account carries a red REAL badge and
 * (REAL ACCOUNT, 2026-11-29) can be chosen only when the bot has real accounts
 * on, through a dialog whose confirm button stays disabled until the account
 * name is typed exactly. A confirmed real account shows "Stop real entries".
 * Current account is highlighted with a checkmark
 */
export function AccountSelector({
  traderId,
  onAccountChanged,
  isRunning = false,
}: AccountSelectorProps) {
  const [isOpen, setIsOpen] = useState(false)
  const [isSelecting, setIsSelecting] = useState(false)
  const [triggerRect, setTriggerRect] = useState<DOMRect | null>(null)
  const [dropdownPos, setDropdownPos] = useState({ top: 0, left: 0, width: 0 })
  // REAL ACCOUNT (2026-11-29): the non-SIM account being confirmed, and what
  // the owner has typed so far. The confirm button needs typed === realPick.
  const [realPick, setRealPick] = useState<string | null>(null)
  const [typedName, setTypedName] = useState('')
  const [isStopping, setIsStopping] = useState(false)

  // Fetch accounts
  const {
    data: accountsData,
    isLoading,
    error,
    mutate,
  } = useSWR<AccountsResponse>(
    traderId ? `accounts-${traderId}` : null,
    () => {
      if (!traderId) return Promise.reject(new Error('No traderId'))
      return api.getAccounts(traderId).catch((err) => {
        console.error('AccountSelector: failed to fetch accounts', err)
        throw err
      })
    },
    { revalidateOnFocus: false, dedupingInterval: 5000 }
  )

  // The trader's PERSISTED chosen account (multi-account Stage 1). "" = none chosen
  // yet → the trader is GATED (does not trade). Show/highlight THIS, not the streamed
  // `current` (which can drift on the NT8 account_balance stream).
  const selectedAccount = accountsData?.selected || ''
  // `current` is the ONE account the shared NT8 connection is streaming (balance /
  // positions / PnL reflect it). It can differ from THIS trader's bound `selected`
  // account when another trader/panel last switched the connection — so the on-screen
  // numbers must be labeled with `current` to avoid masquerading as this trader's.
  const currentAccount = accountsData?.current || ''
  const accounts = accountsData?.accounts || []
  const realOn = accountsData?.real_accounts_on === true
  const realState = accountsData?.real

  // Memoize ref callback to prevent infinite setState loop
  const handleTriggerRef = useCallback((el: HTMLButtonElement | null) => {
    if (el) setTriggerRect(el.getBoundingClientRect())
  }, [])

  // Update dropdown position when opened
  useEffect(() => {
    if (!isOpen || !triggerRect) return

    setDropdownPos({
      top: triggerRect.bottom + 8,
      left: triggerRect.left,
      width: triggerRect.width,
    })

    // Close dropdown when clicking outside
    const handleClickOutside = (e: MouseEvent) => {
      const target = e.target as HTMLElement
      if (!target.closest('[data-account-selector]')) {
        setIsOpen(false)
      }
    }

    // Close dropdown on scroll
    const handleScroll = () => {
      setIsOpen(false)
    }

    document.addEventListener('mousedown', handleClickOutside)
    window.addEventListener('scroll', handleScroll, true)

    return () => {
      document.removeEventListener('mousedown', handleClickOutside)
      window.removeEventListener('scroll', handleScroll, true)
    }
  }, [isOpen, triggerRect])

  const handleSelectAccount = async (
    accountName: string,
    confirmRealAccount?: string
  ) => {
    if (accountName === selectedAccount) {
      setIsOpen(false)
      return
    }

    setIsSelecting(true)
    try {
      if (confirmRealAccount === undefined) {
        await api.selectAccount(traderId, accountName)
      } else {
        await api.selectAccount(traderId, accountName, confirmRealAccount)
      }
      notify.success(
        confirmRealAccount === undefined
          ? `Account switched to ${accountName}`
          : `REAL account ${accountName} confirmed for this trader`
      )
      await mutate()
      onAccountChanged?.()
    } catch (err) {
      const errorMsg =
        err instanceof Error ? err.message : 'Failed to select account'
      notify.error(errorMsg)
    } finally {
      setIsSelecting(false)
      setIsOpen(false)
    }
  }

  const openRealConfirm = (accountName: string) => {
    setIsOpen(false)
    setTypedName('')
    setRealPick(accountName)
  }

  const closeRealConfirm = () => {
    setRealPick(null)
    setTypedName('')
  }

  const confirmReal = async () => {
    if (!realPick || typedName !== realPick) return
    const name = realPick
    closeRealConfirm()
    await handleSelectAccount(name, typedName)
  }

  const handleStopRealEntries = async () => {
    setIsStopping(true)
    try {
      await api.stopRealEntries(traderId)
      notify.success('Real entries stopped — exits keep working')
      await mutate()
    } catch (err) {
      notify.error(
        err instanceof Error ? err.message : 'Failed to stop real entries'
      )
    } finally {
      setIsStopping(false)
    }
  }

  if (isLoading) {
    return (
      <div
        className="flex items-center gap-2 px-3 py-2 rounded border border-vl-neo-gold/20 bg-vl-neo-bg/30 text-sm text-vl-neo-text-muted"
        data-account-selector
      >
        <div className="h-4 w-20 bg-vl-neo-bg/50 rounded animate-pulse" />
      </div>
    )
  }

  if (error) {
    return (
      <div
        className="flex items-center gap-2 px-3 py-2 rounded border border-red-500/30 bg-red-500/5 text-xs text-red-400"
        data-account-selector
      >
        Failed to load accounts
      </div>
    )
  }

  return (
    <div data-account-selector className="relative">
      <button
        ref={handleTriggerRef}
        onClick={() => setIsOpen(!isOpen)}
        onFocus={(e) => setTriggerRect(e.currentTarget.getBoundingClientRect())}
        disabled={isRunning}
        title={
          isRunning
            ? 'Stop the trader first, then choose the account, then start it.'
            : undefined
        }
        className={cn(
          'flex items-center gap-2 px-3 py-2 rounded border transition-all',
          'text-sm font-medium',
          isRunning
            ? 'border-vl-neo-bg/40 bg-vl-neo-bg/10 text-vl-neo-text-muted cursor-not-allowed opacity-70'
            : isOpen
              ? 'border-vl-neo-gold/50 bg-vl-neo-gold/10 text-vl-neo-gold'
              : 'border-vl-neo-gold/20 bg-vl-neo-bg/30 text-vl-neo-text hover:border-vl-neo-gold/40 hover:bg-vl-neo-bg/50'
        )}
      >
        <span className="truncate">
          {selectedAccount ? (
            <>
              Account: <span className="font-semibold">{selectedAccount}</span>
            </>
          ) : (
            <span className="font-semibold text-vl-neo-gold">
              Select an account
            </span>
          )}
        </span>
        <ChevronDown
          className={cn(
            'w-3 h-3 shrink-0 opacity-60 transition-transform',
            isOpen && 'rotate-180'
          )}
        />
      </button>

      {/* Masquerade guard: the shared NT8 connection streams ONE account's balance /
          positions. If it isn't this trader's bound account, say so explicitly so the
          numbers can't be mistaken for this trader's account. */}
      {selectedAccount &&
        currentAccount &&
        currentAccount !== selectedAccount && (
          <div className="mt-1 px-2 py-1 rounded bg-amber-500/10 border border-amber-500/30 text-[11px] leading-tight text-amber-400">
            ⚠ Balance &amp; positions on screen are for{' '}
            <span className="font-semibold">{currentAccount}</span> (the
            connection&apos;s active account). This trader trades{' '}
            <span className="font-semibold">{selectedAccount}</span>.
          </div>
        )}

      {/* REAL ACCOUNT (2026-11-29): the trader's real-account state. The stop
          button works while the trader runs: it turns new entries off at once,
          cancels the account's RESTING entry orders, and keeps exits. */}
      {realState && (
        <div className="mt-1 px-2 py-1 rounded bg-red-600/10 border border-red-600/40 text-[11px] leading-tight text-red-400 flex items-center gap-2">
          <span className="flex-1">
            REAL account{' '}
            <span className="font-semibold">{realState.account}</span>
            {realState.state === 'confirmed'
              ? ' — real money, entries on'
              : ' — exits only (new entries stopped)'}
          </span>
          {realState.state === 'confirmed' && (
            <button
              type="button"
              onClick={handleStopRealEntries}
              disabled={isStopping}
              className="px-2 py-0.5 rounded bg-red-600 text-white font-semibold hover:bg-red-500 disabled:opacity-60"
            >
              Stop real entries
            </button>
          )}
        </div>
      )}

      {/* REAL ACCOUNT confirm dialog: the button stays disabled until the
          account name is typed exactly. */}
      {realPick &&
        typeof document !== 'undefined' &&
        document.body &&
        ReactDOM.createPortal(
          <div className="fixed inset-0 z-[10000] flex items-center justify-center bg-black/60 px-4">
            <div
              role="dialog"
              aria-modal="true"
              aria-labelledby="real-account-confirm-title"
              className="w-full max-w-md rounded border border-red-600/60 bg-[#0B0E11] p-4 shadow-xl"
            >
              <h2
                id="real-account-confirm-title"
                className="text-base font-semibold text-red-400"
              >
                Trade REAL money on {realPick}?
              </h2>
              <p className="mt-2 text-sm text-vl-neo-text-main">
                This trader will place real orders with real money on{' '}
                <span className="font-semibold">{realPick}</span>. Entries need
                the Studio contract cap and daily $ loss limit set; exits are
                never blocked. You can stop real entries at any time.
              </p>
              <label
                htmlFor="real-account-confirm-input"
                className="mt-3 block text-xs text-vl-neo-text-muted"
              >
                Type the account name to confirm
              </label>
              <input
                id="real-account-confirm-input"
                type="text"
                autoComplete="off"
                spellCheck={false}
                value={typedName}
                onChange={(e) => setTypedName(e.target.value)}
                className="mt-1 w-full rounded border border-vl-neo-gold/30 bg-vl-neo-bg/30 px-2 py-1 text-sm text-vl-neo-text-main font-mono"
              />
              <div className="mt-4 flex justify-end gap-2">
                <button
                  type="button"
                  onClick={closeRealConfirm}
                  className="px-3 py-1.5 rounded border border-vl-neo-gold/20 text-sm text-vl-neo-text-main hover:bg-vl-neo-bg/50"
                >
                  Cancel
                </button>
                <button
                  type="button"
                  onClick={confirmReal}
                  disabled={typedName !== realPick || isSelecting}
                  className="px-3 py-1.5 rounded bg-red-600 text-sm font-semibold text-white hover:bg-red-500 disabled:opacity-40 disabled:cursor-not-allowed"
                >
                  Trade real account
                </button>
              </div>
            </div>
          </div>,
          document.body
        )}

      {/* Dropdown Menu — Portal to body to escape parent overflow */}
      {isOpen &&
        typeof document !== 'undefined' &&
        document.body &&
        ReactDOM.createPortal(
          <div
            data-account-selector
            className="fixed z-[9999] rounded border border-vl-neo-gold/20 bg-[#0B0E11] shadow-xl shadow-black/50 max-h-64 overflow-y-auto"
            style={{
              top: `${dropdownPos.top}px`,
              left: `${dropdownPos.left}px`,
              minWidth: `${dropdownPos.width}px`,
            }}
          >
            {accounts.length === 0 ? (
              <div className="px-3 py-2 text-xs text-vl-neo-text-muted text-center">
                Waiting for accounts...
              </div>
            ) : (
              accounts.map((account) => {
                const selectable = account.is_sim || realOn
                return (
                  <button
                    key={account.name}
                    onClick={() => {
                      if (isSelecting) return
                      if (account.is_sim) {
                        handleSelectAccount(account.name)
                      } else if (realOn && account.name !== selectedAccount) {
                        openRealConfirm(account.name)
                      }
                    }}
                    disabled={!selectable || isSelecting}
                    title={
                      !account.is_sim
                        ? realOn
                          ? 'REAL account — real money. You will be asked to type its name to confirm.'
                          : 'Real accounts are switched off on this bot (VL_REAL_ACCOUNTS is not "on")'
                        : ''
                    }
                    className={cn(
                      'w-full flex items-center gap-3 px-3 py-2 text-sm transition-colors border-b border-vl-neo-bg/30 last:border-b-0',
                      selectable
                        ? cn(
                            'text-vl-neo-text-main hover:bg-vl-neo-bg/50 cursor-pointer',
                            account.name === selectedAccount
                              ? 'bg-vl-neo-gold/10 text-vl-neo-gold'
                              : ''
                          )
                        : 'text-vl-neo-text-muted opacity-50 cursor-not-allowed bg-vl-neo-bg/20'
                    )}
                  >
                    <span className="flex-1 text-left truncate">
                      {account.name}
                      {!account.is_sim && (
                        <span
                          data-testid={`real-badge-${account.name}`}
                          className="ml-2 px-1.5 py-0.5 rounded bg-red-600 text-white text-[10px] font-bold tracking-wide"
                        >
                          REAL
                        </span>
                      )}
                    </span>
                    {account.name === selectedAccount && (
                      <Check className="w-4 h-4 text-vl-neo-gold shrink-0" />
                    )}
                  </button>
                )
              })
            )}
          </div>,
          document.body
        )}
    </div>
  )
}
