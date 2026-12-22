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
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { createTable, getCoreRowModel } from '@tanstack/react-table'
import {
  cleanup,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { buildApiParams } from '../../lib/utils'
import { CommonLogsFilterBar } from '../common-logs-filter-bar'
import { UsageLogsProvider } from '../usage-logs-provider'

function FilterFixture() {
  const table = createTable({
    state: { columnVisibility: {} },
    onStateChange: () => undefined,
    renderFallbackValue: null,
    data: [],
    columns: [],
    getCoreRowModel: getCoreRowModel(),
  })
  return (
    <UsageLogsProvider>
      <CommonLogsFilterBar table={table} />
    </UsageLogsProvider>
  )
}

const previousAuth = useAuthStore.getState().auth

async function renderFilter(role: number = ROLE.USER) {
  useAuthStore.getState().auth.setUser({ id: 1, username: 'viewer', role })
  vi.spyOn(api, 'get').mockImplementation(async (url) => ({
    data: {
      success: true,
      data: url.endsWith('/stat') ? { quota: 0, rpm: 0, tpm: 0 } : [],
    },
  }))
  const root = createRootRoute()
  const auth = createRoute({ getParentRoute: () => root, id: '_authenticated' })
  const logs = createRoute({
    getParentRoute: () => auth,
    path: '/usage-logs/$section',
    component: FilterFixture,
    validateSearch: (search: Record<string, unknown>) => search,
  })
  const router = createRouter({
    routeTree: root.addChildren([auth.addChildren([logs])]),
    history: createMemoryHistory({ initialEntries: ['/usage-logs/common'] }),
  })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  )
  await screen.findByRole('combobox', { name: 'Type' })
  return router
}

afterEach(() => {
  cleanup()
  useAuthStore.setState({ auth: previousAuth })
  vi.restoreAllMocks()
})

it('marks only retired log types as deprecated while keeping historical filters selectable', async () => {
  const router = await renderFilter()
  await userEvent.click(screen.getByRole('combobox', { name: 'Type' }))
  for (const label of ['Manage', 'Login']) {
    expect(
      within(
        screen.getByRole('option', { name: new RegExp(`^${label}`) })
      ).getByText('Deprecated')
    ).toBeVisible()
  }
  for (const label of [
    'All Types',
    'Top-up',
    'Consume',
    'System',
    'Error',
    'Refund',
  ]) {
    expect(
      within(screen.getByRole('option', { name: label })).queryByText(
        'Deprecated'
      )
    ).not.toBeInTheDocument()
  }
  await userEvent.click(screen.getByRole('option', { name: /^Manage/ }))
  expect(screen.getByRole('combobox', { name: 'Type' })).toHaveTextContent(
    'Deprecated'
  )
  await userEvent.click(screen.getByRole('button', { name: 'Search' }))
  await waitFor(() =>
    expect(router.state.location.search).toMatchObject({ type: ['3'], page: 1 })
  )
  await userEvent.click(screen.getByRole('combobox', { name: 'Type' }))
  await userEvent.click(screen.getByRole('option', { name: /^Login/ }))
  await userEvent.click(screen.getByRole('button', { name: 'Search' }))
  await waitFor(() =>
    expect(router.state.location.search).toMatchObject({ type: ['7'], page: 1 })
  )
})

it('applies a primary key ID filter and preserves it in the API query until reset', async () => {
  const router = await renderFilter()
  await userEvent.click(screen.getByRole('button', { name: 'Expand' }))
  await userEvent.type(screen.getByRole('textbox', { name: 'ID' }), '401')
  await userEvent.click(screen.getByRole('button', { name: 'Search' }))
  await waitFor(() =>
    expect(router.state.location.search).toMatchObject({ id: '401', page: 1 })
  )
  expect(
    buildApiParams({
      page: 1,
      pageSize: 20,
      searchParams: router.state.location.search,
      isAdmin: false,
    })
  ).toMatchObject({ id: '401' })
  await userEvent.click(screen.getByRole('button', { name: 'Reset' }))
  await waitFor(() =>
    expect(router.state.location.search).not.toHaveProperty('id')
  )
})

it.each([ROLE.USER, ROLE.ADMIN])(
  'hides upstream filters and ignores URL overrides for role %i',
  async (role) => {
    await renderFilter(role)
    await userEvent.click(screen.getByRole('button', { name: 'Expand' }))
    expect(screen.getByPlaceholderText('Message ID')).toBeVisible()
    expect(screen.queryByPlaceholderText('Upstream Request ID')).toBeNull()
    expect(screen.queryByPlaceholderText('Upstream Message ID')).toBeNull()
    const params = buildApiParams({
      page: 1,
      pageSize: 20,
      isAdmin: role === ROLE.ADMIN,
      searchParams: {
        messageId: 'chat-1',
        upstreamMessageId: 'msg-2',
        upstreamRequestId: 'req-3',
      },
    })
    expect(params.message_id).toBe('chat-1')
    expect(params).not.toHaveProperty('upstream_request_id')
    expect(params).not.toHaveProperty('upstream_message_id')
  }
)

it('keeps both upstream filters and client message ID distinct for root until reset', async () => {
  const router = await renderFilter(ROLE.SUPER_ADMIN)
  await userEvent.click(screen.getByRole('button', { name: 'Expand' }))
  await userEvent.type(
    screen.getByRole('textbox', { name: 'Message ID' }),
    'chat-1'
  )
  await userEvent.type(
    screen.getByRole('textbox', { name: 'Upstream Message ID' }),
    'msg-2'
  )
  await userEvent.type(
    screen.getByPlaceholderText('Upstream Request ID'),
    'req-3'
  )
  await userEvent.click(screen.getByRole('button', { name: 'Search' }))
  await waitFor(() =>
    expect(router.state.location.search).toMatchObject({
      messageId: 'chat-1',
      upstreamMessageId: 'msg-2',
      upstreamRequestId: 'req-3',
    })
  )
  expect(
    buildApiParams({
      page: 1,
      pageSize: 20,
      searchParams: router.state.location.search,
      isAdmin: true,
      isRoot: true,
    })
  ).toMatchObject({
    message_id: 'chat-1',
    upstream_message_id: 'msg-2',
    upstream_request_id: 'req-3',
  })
  await userEvent.click(screen.getByRole('button', { name: 'Reset' }))
  await waitFor(() => {
    expect(router.state.location.search).not.toHaveProperty('messageId')
    expect(router.state.location.search).not.toHaveProperty('upstreamMessageId')
    expect(router.state.location.search).not.toHaveProperty('upstreamRequestId')
  })
})
