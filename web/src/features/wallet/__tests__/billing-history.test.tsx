/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import { useAuthStore } from '@/stores/auth-store'

import { BillingHistoryDialog } from '../components/dialogs/billing-history-dialog'
import type { TopupRecord } from '../types'

const baseRecord: TopupRecord = {
  id: 1,
  user_id: 42,
  amount: 20,
  money: 20,
  trade_no: 'paid-order',
  payment_method: 'alipay',
  create_time: 1660000000,
  status: 'success',
}

const response = (items: TopupRecord[], total = items.length) => ({
  data: { success: true, data: { items, total } },
})

afterEach(() => useAuthStore.getState().auth.setUser(null))

it.each([
  { role: 1, path: '/api/user/topup/self' },
  { role: 10, path: '/api/user/topup' },
])(
  'shows paid orders by default and searches the selected category for role $role',
  async ({ role, path }) => {
    useAuthStore.getState().auth.setUser({ id: 42, username: 'receiver', role })
    const calls: URL[] = []
    let finishSecondPage:
      | ((value: ReturnType<typeof response>) => void)
      | undefined
    vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
      const request = new URL(url, 'https://example.test')
      calls.push(request)
      const query = request.searchParams
      if (query.get('category') === 'gateway') {
        if (query.get('p') === '2') {
          return new Promise<ReturnType<typeof response>>((resolve) => {
            finishSecondPage = resolve
          })
        }
        return response([baseRecord], 20)
      }
      return response([
        {
          ...baseRecord,
          amount: 0,
          money: 0,
          trade_no: 'reward-order',
          reward_points: '500',
          reward_expires_at: 1800000000,
        },
      ])
    })
    render(<BillingHistoryDialog open onOpenChange={vi.fn()} />)
    expect(
      screen.getByRole('tab', { name: 'Gateway top-ups' })
    ).toHaveAttribute('aria-selected', 'true')
    await screen.findByText('paid-order')
    fireEvent.click(screen.getByRole('button', { name: 'Next page' }))
    await waitFor(() => expect(finishSecondPage).toBeDefined())
    fireEvent.click(screen.getByRole('tab', { name: 'Community rewards' }))
    const panel = await screen.findByRole('tabpanel', {
      name: 'Community rewards',
    })
    await within(panel).findByText('reward-order')
    expect(within(panel).getByText('500')).toBeVisible()
    expect(within(panel).getByText('Expires at')).toBeVisible()
    expect(within(panel).queryByText('Payment')).toBeNull()
    expect(Boolean(within(panel).queryByText('User ID: 42'))).toBe(role === 10)
    expect(calls.at(-1)?.searchParams.get('p')).toBe('1')
    await act(async () => {
      finishSecondPage?.(response([{ ...baseRecord, trade_no: 'late-payment' }]))
    })
    expect(within(panel).queryByText('late-payment')).toBeNull()
    fireEvent.change(within(panel).getByRole('textbox'), {
      target: { value: 'reward-order' },
    })
    await waitFor(() =>
      expect(calls.at(-1)?.searchParams.get('keyword')).toBe('reward-order')
    )
    expect(calls.at(-1)?.searchParams.get('category')).toBe('community')
    expect(calls.every((call) => call.pathname === path)).toBe(true)
  }
)

it('shows original USD for older grants and identifies missing receipts without inventing a value', async () => {
  vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
    if (
      new URL(url, 'https://example.test').searchParams.get('category') ===
      'gateway'
    ) {
      return response([])
    }
    return response([
      { ...baseRecord, id: 2, trade_no: 'old-amount', amount: 123, money: 0 },
      { ...baseRecord, id: 3, trade_no: 'no-snapshot', amount: 0, money: 0 },
    ])
  })
  render(<BillingHistoryDialog open onOpenChange={vi.fn()} />)
  fireEvent.click(screen.getByRole('tab', { name: 'Community rewards' }))
  const panel = within(
    await screen.findByRole('tabpanel', { name: 'Community rewards' })
  )
  expect(await panel.findByText('1.23 USD')).toBeVisible()
  expect(panel.getByText('Reward details unavailable')).toBeVisible()
  expect(panel.queryByText('Credited points')).toBeNull()
  expect(panel.queryByText('Expires at')).toBeNull()
  expect(panel.queryByText('0')).toBeNull()
})
