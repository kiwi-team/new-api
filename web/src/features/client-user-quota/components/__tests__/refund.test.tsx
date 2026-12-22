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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  cleanup,
  render,
  screen,
  waitFor,
  within,
  fireEvent,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { UIDRefundDialog } from '../uid-refund-dialog'

const endpoint = '/api/admin/uid-refunds'
const day = '2026-12-21T00:12:30+08:00'
const record = {
  id: 2,
  project_name: 'A',
  plan_id: 4,
  operator_id: 1,
  reason: 'credit',
  refund_no: 'receipt',
  refund_quota: 50000000,
  created_at: Date.parse('2026-12-14T00:12:30+08:00') / 1000,
  operated_at: Date.parse(day) / 1000,
  logged_at: Date.parse(day) / 1000,
}

function openRefund(role: number) {
  vi.setSystemTime(Date.parse(day))
  useAuthStore.getState().auth.setUser({ id: 1, username: 'operator', role })
  const saved = vi.fn()
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const get = vi.spyOn(api, 'get').mockImplementation(async (url) => {
    if (url.endsWith('/history')) {
      return { data: { success: true, data: [record] } }
    }
    return {
      data: {
        success: true,
        data: [
          {
            allocation_id: 7,
            project_name: 'A',
            plan_name: 'Research',
            plan_id: 4,
          },
        ],
      },
    }
  })
  const post = vi.spyOn(api, 'post').mockImplementation(async (url) => {
    if (url.endsWith('/commit')) {
      return { data: { success: true, data: { log_pending: false } } }
    }
    return {
      data: {
        success: true,
        data: {
          refund: record,
          monthly_used: 250000000,
          scope_used: 125000000,
        },
      },
    }
  })
  render(
    <QueryClientProvider client={client}>
      <UIDRefundDialog uid='100' onClose={vi.fn()} onSaved={saved} />
    </QueryClientProvider>
  )
  return { get, post, saved, user: userEvent.setup() }
}

afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.restoreAllMocks()
  useAuthStore.getState().auth.reset()
})

it.each([ROLE.USER, ROLE.ADMIN])(
  'keeps the credit form and project lookup private for role %i',
  (role) => {
    const { get, post } = openRefund(role)
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(get).not.toHaveBeenCalled()
    expect(post).not.toHaveBeenCalled()
  }
)

it('credits the selected allocation at the previous Monday in UTC+8 without fetching individual charges', async () => {
  const { get, post, saved, user } = openRefund(ROLE.SUPER_ADMIN)
  await screen.findByRole('option', { name: 'A / Research #4' })
  expect(screen.queryByRole('checkbox')).toBeNull()
  await user.selectOptions(screen.getByRole('combobox'), '7')
  await user.click(screen.getByRole('button', { name: 'Last Monday' }))
  await user.type(screen.getByLabelText('Refund amount (USD)'), '100')
  await user.type(screen.getByLabelText('Reason'), 'credit')
  await user.click(screen.getByRole('button', { name: 'Preview' }))
  const dialog = await screen.findByRole('alertdialog')
  expect(dialog).toHaveTextContent('2026-12-14 00:12:30')
  expect(dialog).toHaveTextContent('$500 → $400')
  expect(dialog).toHaveTextContent('$250 → $150')
  expect(get.mock.calls.map(([url]) => url)).toEqual([
    '/api/cliend_user_quota/project-allocations',
  ])
  const payload = {
    uid: '100',
    allocation_id: 7,
    created_at: record.created_at,
    reason: 'credit',
    amount_usd: '100',
  }
  expect(post.mock.calls).toEqual([[`${endpoint}/preview`, payload]])
  expect(saved).not.toHaveBeenCalled()
  await user.click(within(dialog).getByRole('button', { name: 'Refund' }))
  await waitFor(() => expect(saved).toHaveBeenCalledTimes(1))
  expect(post.mock.calls[1]).toEqual([
    `${endpoint}/commit`,
    { ...payload, refund_no: 'receipt' },
  ])
})

it('uses the non-project budget by default, rejects future time and accepts a custom time yesterday', async () => {
  const { post, user } = openRefund(ROLE.SUPER_ADMIN)
  await screen.findByRole('option', { name: 'A / Research #4' })
  await user.type(screen.getByLabelText('Refund amount (USD)'), '12.50')
  await user.type(screen.getByLabelText('Reason'), 'manual')
  const time = screen.getByLabelText('Time')
  fireEvent.change(time, { target: { value: '17:21:05' } })
  const button = screen.getByRole('button', { name: 'Preview' })
  expect(button).toBeDisabled()
  expect(post).not.toHaveBeenCalled()
  await user.click(screen.getByRole('button', { name: 'Yesterday' }))
  fireEvent.change(time, { target: { value: '17:21:05' } })
  await user.click(button)
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith(`${endpoint}/preview`, {
      uid: '100',
      allocation_id: 0,
      amount_usd: '12.50',
      reason: 'manual',
      created_at: Date.parse('2026-12-20T17:21:05+08:00') / 1000,
    })
  )
})

it('keeps billing time separate from the actual operation in refund history', async () => {
  const { user, post } = openRefund(ROLE.SUPER_ADMIN)
  await user.click(screen.getByRole('button', { name: 'Refund history' }))
  expect(await screen.findByText('2026-12-14 00:12:30')).toBeVisible()
  expect(screen.getByText('2026-12-21 00:12:30')).toBeVisible()
  expect(post).not.toHaveBeenCalled()
})
