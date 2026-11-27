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
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { SettingsPageProvider } from '@/features/system-settings/components/settings-page-context'
import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { EnginePanel } from '../engine-panel'
import { AlertHistoryPanel } from '../history-panel'
import { AlertPolicySection } from '../policy-section'
import { ReplayResults } from '../rule-replay'

vi.mock('@/components/datetime-picker', () => ({
  DateTimePicker: ({
    value,
    onChange,
    placeholder,
  }: {
    value?: Date
    onChange: (date: Date) => void
    placeholder: string
  }) => (
    <input
      aria-label={placeholder}
      defaultValue={value?.toISOString()}
      onChange={(e) => onChange(new Date(e.target.value))}
    />
  ),
}))
const policy = {
  revision: 14,
  mode: 'off',
  retention_hours: 72,
  cleanup_interval_minutes: 60,
  sample_channel_ids: [],
  sample_bps: 0,
  isolated_log_storage: false,
}
afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  useAuthStore.getState().auth.reset()
})

it('shows a clock warm-up on the affected replica when the responding replica is healthy', async () => {
  const ready = {
    node_id: 'gateway-a',
    boot_id: 'a',
    mode: 'observe',
    revision: 14,
    confirmed_at: 0,
    last_collected_at: 0,
  }
  vi.spyOn(api, 'request').mockResolvedValue({
    data: {
      success: true,
      data: {
        enabled: true,
        mode: 'observe',
        revision: 14,
        dropped: 0,
        reason: '',
        sources: [
          ready,
          {
            ...ready,
            node_id: 'gateway-b',
            boot_id: 'b',
            reason: 'clock_warming_up',
          },
        ],
      },
    },
  })
  const client = new QueryClient()
  render(
    <QueryClientProvider client={client}>
      <EnginePanel />
    </QueryClientProvider>
  )
  const affected = await screen.findByRole('row', { name: /gateway-b/ })
  expect(affected).toHaveTextContent(
    'Clock adjusted. Waiting for a complete minute of stable time.'
  )
  expect(screen.getByRole('row', { name: /gateway-a/ })).not.toHaveTextContent(
    'Clock adjusted'
  )
  client.clear()
})

it('saves retention and sampling without resubmitting retired storage settings from an older server', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, role: ROLE.SUPER_ADMIN } as NonNullable<
      ReturnType<typeof useAuthStore.getState>['auth']['user']
    >)
  const req = vi.spyOn(api, 'request').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...policy,
        min_free_bytes: 2 ** 30,
        capacity_bytes: 2 ** 31,
        table_capacity_bytes: { alert_observations: 2 ** 28 },
      },
    },
  })
  const actions = document.createElement('div')
  document.body.appendChild(actions)
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const user = userEvent.setup()
  try {
    render(
      <QueryClientProvider client={client}>
        <SettingsPageProvider actionsContainer={actions}>
          <AlertPolicySection />
        </SettingsPageProvider>
      </QueryClientProvider>
    )
    await user.click(
      await screen.findByRole('switch', { name: 'Enable alert collection' })
    )
    const database = screen.getByRole('switch', {
      name: 'A separate log database is configured for alerts',
    })
    expect(database).toHaveAccessibleDescription(
      'Use different databases for business data and alert logs. On the same PostgreSQL or MySQL instance, the two databases can share CPU and disk.'
    )
    await user.click(database)
    expect(screen.queryByText(/cleanup threshold/i)).not.toBeInTheDocument()
    expect(
      screen.queryByLabelText('alert_observations')
    ).not.toBeInTheDocument()
    expect(screen.queryByLabelText(/disk reserve/i)).not.toBeInTheDocument()
    fireEvent.change(screen.getByLabelText('Retention (hours)'), {
      target: { value: '48' },
    })
    fireEvent.change(screen.getByLabelText('Cleanup interval (minutes)'), {
      target: { value: '120' },
    })
    fireEvent.change(screen.getByLabelText('Diagnostic detail sampling (%)'), {
      target: { value: '0.5' },
    })
    fireEvent.change(screen.getByLabelText('Diagnostic sample channel IDs'), {
      target: { value: '5, 7' },
    })
    await user.click(screen.getByRole('button', { name: 'Save Changes' }))
    await waitFor(() =>
      expect(req).toHaveBeenCalledWith(
        expect.objectContaining({
          url: '/api/alerts/settings',
          method: 'PUT',
          data: {
            ...policy,
            mode: 'observe',
            isolated_log_storage: true,
            cleanup_interval_minutes: 120,
            retention_hours: 48,
            sample_bps: 50,
            sample_channel_ids: [5, 7],
          },
        })
      )
    )
  } finally {
    actions.remove()
    client.clear()
  }
})

it('explains each policy field without enabling collection or submitting the form', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, role: ROLE.SUPER_ADMIN } as NonNullable<
      ReturnType<typeof useAuthStore.getState>['auth']['user']
    >)
  const req = vi.spyOn(api, 'request').mockResolvedValue({
    data: { success: true, data: policy },
  })
  const client = new QueryClient()
  render(
    <QueryClientProvider client={client}>
      <AlertPolicySection />
    </QueryClientProvider>
  )
  const user = userEvent.setup()
  const enabled = await screen.findByRole('switch', {
    name: 'Enable alert collection',
  })
  expect(
    screen.getByRole('combobox', {
      name: 'Allowed behavior for all alert rules',
    })
  ).toHaveAccessibleDescription(
    /up to 30 seconds.*Manually pausing a model takes at least 30 seconds.*rechecks the rule on a later cycle.*only if the condition still holds.*Feishu notifications can be sent independently during the wait/
  )
  const topics = [
    ['Enable alert collection', /delete history by time range/],
    ['A separate log database is configured for alerts', /LOG_SQL_DSN/],
    ['Allowed behavior for all alert rules', /actions enabled in a rule/],
    ['Retention (hours)', /72 hours/],
    ['Cleanup interval (minutes)', /ClickHouse uses its own TTL/],
    [
      'Diagnostic detail sampling (%)',
      /At 0%, rules still count matching calls/,
    ],
    [
      'Diagnostic sample channel IDs',
      /Leave blank to save no diagnostic samples/,
    ],
  ] as const
  expect(
    screen.queryByRole('button', { name: /learn more: log disk reserve/i })
  ).not.toBeInTheDocument()
  for (const [label, expected] of topics) {
    const trigger = screen.getByRole('button', { name: `Learn more: ${label}` })
    trigger.focus()
    await user.keyboard('{Enter}')
    const tip = await screen.findByRole('dialog', { name: label })
    expect(tip).toHaveAccessibleDescription(expected)
    expect(trigger).toHaveAttribute('aria-expanded', 'true')
    await user.keyboard('{Escape}')
    await waitFor(() => expect(trigger).toHaveFocus())
    expect(trigger).toHaveAttribute('aria-expanded', 'false')
  }
  expect(enabled).not.toBeChecked()
  expect(
    screen.getByRole('combobox', {
      name: 'Allowed behavior for all alert rules',
    })
  ).toBeDisabled()
  expect(req.mock.calls.map(([input]) => input.method)).toEqual(['GET'])
  client.clear()
})

it('confirms an explicit half-open UTC range and retries an ambiguous cleanup with the same ID', async () => {
  let attempts = 0
  const req = vi.spyOn(api, 'request').mockImplementation(async (conf) => {
    if (conf.url?.endsWith('history/cleanup')) {
      if (++attempts === 1) throw new Error('Unavailable')
      return { data: { success: true, data: { id: 'cleanup' } } }
    }
    return {
      data: {
        success: true,
        data: {
          tasks: [
            {
              id: 'old-task',
              kind: 'capacity',
              scope: 'total',
              status: 'superseded',
              error: 'capacity_cleanup_retired',
              start_at: 0,
              end_at: Number.MAX_VALUE,
              created_at: 1794240000000,
              target: 512,
              removed: 256,
            },
          ],
          disk_sample_valid: true,
          free_bytes: 2 ** 32,
          space_observed_at: Date.UTC(2042, 0, 1, 12),
          next_run_at: 1794240120000,
          skipped: 2,
          expiry_lag_ms: { alert_observations: 5500 },
          last_cleaned_at: { alert_observations: 1794240060000 },
          gaps_incomplete: true,
          gaps: [
            {
              start_at: 1794240000000,
              end_at: 1794240060000,
              reason: 'late_input',
            },
          ],
        },
      },
    }
  })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  render(
    <QueryClientProvider client={client}>
      <AlertHistoryPanel />
    </QueryClientProvider>
  )
  expect(await screen.findByRole('button', { name: 'Delete' })).toBeDisabled()
  expect(req.mock.calls.map(([config]) => config.url)).toEqual([
    '/api/alerts/history',
  ])
  expect(
    screen.queryByRole('columnheader', { name: /Threshold|Disk usage/i })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByText(/free disk space|4 GiB|2042/i)
  ).not.toBeInTheDocument()
  expect(screen.getByText(/Next scheduled cleanup/)).toHaveTextContent(/2026/)
  expect(screen.getByText(/Skipped cleanups/)).toHaveTextContent('2')
  expect(
    screen.getByRole('row', { name: /alert_observations/ })
  ).toHaveTextContent('6 s')
  const historicalTask = screen.getByRole('row', {
    name: /Capacity-based cleanup/i,
  })
  expect(historicalTask).toHaveTextContent('256 / 512')
  expect(historicalTask).toHaveTextContent(
    'Stopped · Capacity-based cleanup has been retired.'
  )
  expect(
    screen.getByRole('heading', { name: 'Known coverage gaps' })
  ).toBeInTheDocument()
  expect(screen.getByText('Late observations')).toBeInTheDocument()
  expect(
    screen.getByText('Some coverage gap records could not be loaded.')
  ).toBeInTheDocument()
  fireEvent.change(screen.getByLabelText('Start time'), {
    target: { value: '2026-11-10T00:00:30+08:00' },
  })
  fireEvent.change(screen.getByLabelText('End time'), {
    target: { value: '2026-11-10T01:01:05+08:00' },
  })
  const user = userEvent.setup()
  await user.click(screen.getByRole('button', { name: 'Delete' }))
  const confirm = within(await screen.findByRole('alertdialog'))
  expect(confirm.getByText(/2026-11-09T16:00:30.000Z/)).toBeInTheDocument()
  await user.click(confirm.getByRole('button', { name: 'Continue' }))
  await confirm.findByRole('alert')
  await user.click(confirm.getByRole('button', { name: 'Continue' }))
  await waitFor(() => expect(attempts).toBe(2))
  const calls = req.mock.calls
    .map(([conf]) => conf)
    .filter((conf) => conf.url?.endsWith('/history/cleanup'))
  expect(calls[0].data).toEqual({
    request_id: expect.stringMatching(/^[0-9a-f]{32}$/),
    start: '2026-11-09T16:00:30.000Z',
    end: '2026-11-09T17:01:05.000Z',
  })
  expect(calls[1].data).toEqual(calls[0].data)
  client.clear()
})

it('shows replay hits only with sufficient coverage and keeps incomplete series out of the trend', () => {
  const target = { type: 'account', id: 7, model: '', name: 'Account 7' }
  const preview = {
    target,
    at: 60000,
    matched: true,
    measurement: {
      status: 'complete',
      value: '5000',
      samples: '3',
      traffic: { count: '3', baseline_scaled: '60000', current_complete: true },
    },
  }
  const { rerender } = render(
    <ReplayResults
      metric='request_volume_change'
      points={[preview, { ...preview, at: 120000 }]}
    />
  )
  expect(screen.getByRole('figure')).toHaveTextContent('Account 7')
  expect(screen.getAllByText('Yes')).toHaveLength(2)
  rerender(
    <ReplayResults
      metric='request_volume_change'
      points={[
        preview,
        {
          ...preview,
          at: 120000,
          matched: false,
          measurement: { ...preview.measurement, status: 'partial' },
        },
      ]}
    />
  )
  expect(screen.queryByRole('figure')).toBeNull()
  expect(screen.queryByText('No')).toBeNull()
})
