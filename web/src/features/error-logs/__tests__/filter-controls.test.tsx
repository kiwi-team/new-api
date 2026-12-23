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
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import type { AxiosResponse } from 'axios'
import i18next from 'i18next'
import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest'

import { toIntlLocale } from '@/i18n/languages'
import { api } from '@/lib/api'
import { formatNumber } from '@/lib/format'
import { Route as errorLogsRoute } from '@/routes/_authenticated/error-logs/index'
import { useAuthStore } from '@/stores/auth-store'

const originalAdapter = api.defaults.adapter
const listRequests = vi.fn()
const summaryRequests = vi.fn()
const exportRequests = vi.fn()
const overview = {
  total: 1200,
  requests: 1101,
  client_uids: 16,
  channels: 3,
  server_errors: 900,
  rate_limited: 300,
  start: 100,
  end: 129,
  bucket_seconds: 10,
  trend: [250, 700, 250],
  top_errors: [
    {
      status_code: 502,
      error_code: 'network',
      sample: 'Connection closed',
      total: 900,
      requests: 801,
    },
    {
      status_code: 429,
      error_code: '',
      sample: 'Please retry',
      total: 300,
      requests: 300,
    },
  ],
  top_channels: [
    { channel_id: 9, channel_name: 'Main upstream', total: 900 },
    { channel_id: 0, channel_name: '', total: 300 },
  ],
  top_models: [{ model_name: 'test-model', total: 890 }],
}
let summaryResponse: unknown
const queryClients: QueryClient[] = []
let logMessage: string

function apiResponse(config: AxiosResponse['config'], data: unknown) {
  return {
    data,
    status: 200,
    statusText: 'OK',
    headers: {},
    config,
  }
}

async function renderPage() {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  queryClients.push(queryClient)
  const rootRoute = createRootRoute()
  const authenticatedRoute = createRoute({
    getParentRoute: () => rootRoute,
    id: '_authenticated',
  })
  errorLogsRoute.update({
    id: '/error-logs/',
    path: '/error-logs/',
    getParentRoute: () => authenticatedRoute,
  } as never)
  const router = createRouter({
    routeTree: rootRoute.addChildren([
      authenticatedRoute.addChildren([errorLogsRoute]),
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/403',
        component: () => <p>Forbidden</p>,
      }),
    ]),
    history: createMemoryHistory({ initialEntries: ['/error-logs?page=1'] }),
  })
  await router.load()

  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  )
}

describe('error log filter controls', () => {
  beforeEach(() => {
    logMessage = 'Initial upstream failure'
    summaryResponse = { success: true, data: overview }
    vi.spyOn(window, 'scrollTo').mockImplementation(() => undefined)
    useAuthStore.getState().auth.setUser({
      id: 1,
      username: 'root',
      role: 100,
    })
    api.defaults.adapter = async (config) => {
      if (config.url === '/api/data/token-list') {
        return apiResponse(config, {
          success: true,
          data: [{ id: 7, name: 'Alpha Key' }],
        })
      }
      if (config.url === '/api/channel/channel-name-list') {
        return apiResponse(config, {
          success: true,
          data: [{ id: 9, name: 'Primary Channel' }],
        })
      }
      if (config.url?.startsWith('/api/cliend_user_quota')) {
        return apiResponse(config, {
          success: true,
          data: {
            items: [{ client_user_id: 'cust-42', client_name: 'Acme' }],
          },
        })
      }
      if (config.url === '/api/log/error-logs/export') {
        exportRequests(config.params)
        return apiResponse(config, new Blob(['sample']))
      }
      if (config.url === '/api/log/error-logs/summary') {
        summaryRequests(config.params)
        return apiResponse(config, summaryResponse)
      }
      if (config.url === '/api/log/error-logs') {
        listRequests(config.params)
        return apiResponse(config, {
          success: true,
          data: {
            items: logMessage
              ? [
                  {
                    id: 401,
                    created_at: 1_793_750_400,
                    message: config.params.error_code
                      ? 'Focused failure'
                      : logMessage,
                    request_path: '/v1/messages',
                    ip: '2001:db8::42',
                  },
                ]
              : [],
            total: logMessage ? 21 : 0,
            page: config.params.p,
            page_size: 20,
          },
        })
      }
      return apiResponse(config, {
        success: true,
        data: { items: [], total: 0, page: 1, page_size: 20 },
      })
    }
  })

  afterEach(() => {
    cleanup()
    for (const queryClient of queryClients.splice(0)) queryClient.clear()
    vi.useRealTimers()
    api.defaults.adapter = originalAdapter
    useAuthStore.getState().auth.reset()
  })

  test('admin is redirected before the error log filters can be accessed', async () => {
    useAuthStore.getState().auth.setUser({ id: 2, username: 'admin', role: 10 })
    await renderPage()
    expect(await screen.findByText('Forbidden')).toBeVisible()
    expect(summaryRequests).not.toHaveBeenCalled()
    expect(screen.queryByLabelText('Upstream Message ID')).toBeNull()
    expect(screen.queryByLabelText('Upstream Request ID')).toBeNull()
  })

  test('root can filter errors by both upstream IDs', async () => {
    await renderPage()
    const query = screen.getByRole('button', { name: 'Query' })
    await waitFor(() => expect(query).toBeEnabled())
    const more = screen.getByRole('button', { name: 'More filters' })
    expect(more).toHaveAttribute('aria-expanded', 'false')
    fireEvent.click(more)
    expect(more).toHaveAttribute('aria-expanded', 'true')
    fireEvent.change(screen.getByLabelText('Upstream Request ID'), {
      target: { value: ' req-provider ' },
    })
    fireEvent.change(screen.getByLabelText('Upstream Message ID'), {
      target: { value: ' msg-provider ' },
    })
    fireEvent.click(query)
    await waitFor(() =>
      expect(listRequests).toHaveBeenLastCalledWith(
        expect.objectContaining({
          upstream_request_id: 'req-provider',
          upstream_message_id: 'msg-provider',
        })
      )
    )
  })

  test('channel, key, and client UID filters expose searchable options', async () => {
    await renderPage()
    const channelInput = screen.getByRole('combobox', { name: 'Channel ID' })
    const keyInput = screen.getByRole('combobox', { name: 'Key ID' })
    const clientUidInput = screen.getByRole('combobox', { name: 'Client UID' })

    for (const input of [channelInput, keyInput, clientUidInput]) {
      expect(input).toHaveAttribute('aria-autocomplete', 'list')
    }

    fireEvent.focus(channelInput)
    fireEvent.change(channelInput, { target: { value: 'primary' } })
    expect(
      await screen.findByRole('option', { name: 'Primary Channel (ID: 9)' })
    ).toBeVisible()

    fireEvent.focus(keyInput)
    fireEvent.change(keyInput, { target: { value: 'alpha' } })
    expect(
      await screen.findByRole('option', { name: 'Alpha Key (ID: 7)' })
    ).toBeVisible()

    fireEvent.focus(clientUidInput)
    fireEvent.change(clientUidInput, { target: { value: 'cust' } })
    expect(
      await screen.findByRole('option', { name: 'cust-42 (Acme)' })
    ).toBeVisible()
  })

  test('the list displays row IDs, request paths and IPs and applies ID and IP filters on Query', async () => {
    await renderPage()
    expect(await screen.findByRole('cell', { name: '401' })).toBeVisible()
    expect(screen.getByRole('cell', { name: '/v1/messages' })).toBeVisible()
    expect(screen.getByRole('cell', { name: '2001:db8::42' })).toBeVisible()
    fireEvent.click(screen.getByRole('button', { name: 'More filters' }))
    fireEvent.change(screen.getByLabelText('ID'), {
      target: { value: ' 401 ' },
    })
    fireEvent.change(screen.getByLabelText('IP Address'), {
      target: { value: ' 2001:db8::42 ' },
    })
    expect(listRequests).toHaveBeenCalledTimes(1)
    fireEvent.click(screen.getByRole('button', { name: 'Query' }))
    await waitFor(() =>
      expect(listRequests).toHaveBeenLastCalledWith(
        expect.objectContaining({ p: 1, id: '401', ip: '2001:db8::42' })
      )
    )
    await waitFor(() =>
      expect(screen.getByRole('button', { name: 'Query' })).toBeEnabled()
    )
    fireEvent.change(screen.getByLabelText('ID'), { target: { value: '' } })
    fireEvent.change(screen.getByLabelText('IP Address'), {
      target: { value: '' },
    })
    fireEvent.click(screen.getByRole('button', { name: 'Query' }))
    await waitFor(() =>
      expect(listRequests).toHaveBeenLastCalledWith(
        expect.not.objectContaining({
          id: expect.anything(),
          ip: expect.anything(),
        })
      )
    )
  })

  test('a selected error-log filter can be cleared', async () => {
    await renderPage()
    const channelInput = screen.getByRole('combobox', { name: 'Channel ID' })

    fireEvent.focus(channelInput)
    fireEvent.change(channelInput, { target: { value: '9' } })
    fireEvent.keyDown(channelInput, { key: 'Enter' })

    await waitFor(() => {
      expect(channelInput).toHaveValue('9')
    })
    const inputContainer = channelInput.parentElement
    expect(inputContainer).not.toBeNull()
    fireEvent.click(
      within(inputContainer as HTMLElement).getByRole('button', {
        name: 'Clear',
      })
    )

    expect(channelInput).toHaveValue('')
    expect(
      within(inputContainer as HTMLElement).queryByRole('button', {
        name: 'Clear',
      })
    ).toBeNull()
  })

  test('time filtering uses the common log compact range picker', async () => {
    await renderPage()

    const rangeTrigger = screen.getByRole('button', {
      name: /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} ~ \d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/,
    })
    fireEvent.click(rangeTrigger)

    expect(screen.getByLabelText('Start Time')).toHaveAttribute(
      'type',
      'datetime-local'
    )
    expect(screen.getByLabelText('End Time')).toHaveAttribute(
      'type',
      'datetime-local'
    )
    expect(screen.getByRole('button', { name: 'Today' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '7 Days' })).toBeInTheDocument()
    expect(
      screen.getByRole('button', { name: 'This week' })
    ).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '30 Days' })).toBeInTheDocument()
    expect(
      screen.getByRole('button', { name: 'Current month' })
    ).toBeInTheDocument()
  })

  test('opening the page displays and requests one hour before and after the current time', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(new Date('2026-11-04T12:30:45'))

    await renderPage()
    fireEvent.click(
      screen.getByRole('button', {
        name: '2026-11-04 11:30:45 ~ 2026-11-04 13:30:45',
      })
    )

    expect(screen.getByLabelText('Start Time')).toHaveValue(
      '2026-11-04T11:30:45.000'
    )
    expect(screen.getByLabelText('End Time')).toHaveValue(
      '2026-11-04T13:30:45.000'
    )
    await waitFor(() => {
      expect(listRequests).toHaveBeenCalledExactlyOnceWith({
        p: 1,
        page_size: 20,
        start_timestamp: new Date('2026-11-04T11:30:45').getTime() / 1000,
        end_timestamp: new Date('2026-11-04T13:30:45').getTime() / 1000,
      })
    })
  })

  test('repeated Query clicks with unchanged filters request and render the latest results', async () => {
    await renderPage()
    expect(await screen.findByText('Initial upstream failure')).toBeVisible()
    const queryButton = screen.getByRole('button', { name: 'Query' })
    await waitFor(() => expect(queryButton).toBeEnabled())
    fireEvent.click(queryButton)
    await waitFor(() => {
      expect(listRequests).toHaveBeenCalledTimes(2)
      expect(queryButton).toBeEnabled()
    })

    logMessage = 'Latest upstream failure'
    fireEvent.click(queryButton)

    expect(await screen.findByText('Latest upstream failure')).toBeVisible()
    expect(screen.queryByText('Initial upstream failure')).toBeNull()
    expect(listRequests).toHaveBeenCalledTimes(3)
    await waitFor(() => expect(queryButton).toBeEnabled())

    logMessage = ''
    fireEvent.click(queryButton)

    expect(
      await screen.findByText('No error logs for this range')
    ).toBeVisible()
    expect(screen.queryByText('Latest upstream failure')).toBeNull()
    expect(listRequests).toHaveBeenCalledTimes(4)
  })

  test('Query applies edited filters and refreshes previously cached conditions', async () => {
    await renderPage()
    expect(await screen.findByText('Initial upstream failure')).toBeVisible()
    const queryButton = screen.getByRole('button', { name: 'Query' })
    await waitFor(() => expect(queryButton).toBeEnabled())
    fireEvent.click(queryButton)
    await waitFor(() => {
      expect(listRequests).toHaveBeenCalledTimes(2)
      expect(queryButton).toBeEnabled()
    })

    fireEvent.change(screen.getByLabelText('Request ID'), {
      target: { value: ' req-latest ' },
    })
    expect(listRequests).toHaveBeenCalledTimes(2)
    logMessage = 'Filtered upstream failure'
    fireEvent.click(queryButton)
    expect(await screen.findByText('Filtered upstream failure')).toBeVisible()
    expect(summaryRequests).toHaveBeenLastCalledWith(
      expect.objectContaining({ request_id: 'req-latest' })
    )
    expect(listRequests).toHaveBeenLastCalledWith(
      expect.objectContaining({ p: 1, request_id: 'req-latest' })
    )
    await waitFor(() => expect(queryButton).toBeEnabled())

    fireEvent.change(screen.getByLabelText('Request ID'), {
      target: { value: '' },
    })
    logMessage = 'Refreshed unfiltered failure'
    fireEvent.click(queryButton)

    expect(
      await screen.findByText('Refreshed unfiltered failure')
    ).toBeVisible()
    expect(listRequests).toHaveBeenCalledTimes(4)
    expect(listRequests).toHaveBeenLastCalledWith(
      expect.not.objectContaining({ request_id: expect.anything() })
    )
  })

  test('Query from a later page refreshes the cached first page', async () => {
    await renderPage()
    expect(await screen.findByText('Initial upstream failure')).toBeVisible()
    const queryButton = screen.getByRole('button', { name: 'Query' })
    await waitFor(() => expect(queryButton).toBeEnabled())
    fireEvent.click(queryButton)
    await waitFor(() => {
      expect(listRequests).toHaveBeenCalledTimes(2)
      expect(queryButton).toBeEnabled()
    })
    fireEvent.click(screen.getByRole('button', { name: 'Next' }))
    await waitFor(() => {
      expect(listRequests).toHaveBeenLastCalledWith(
        expect.objectContaining({ p: 2 })
      )
      expect(queryButton).toBeEnabled()
    })

    logMessage = 'Refreshed first page failure'
    fireEvent.click(queryButton)

    expect(
      await screen.findByText('Refreshed first page failure')
    ).toBeVisible()
    expect(screen.getByRole('button', { name: 'Previous' })).toBeDisabled()
    expect(listRequests).toHaveBeenCalledTimes(4)
    expect(listRequests).toHaveBeenLastCalledWith(
      expect.objectContaining({ p: 1 })
    )
  })

  test('status and error code inputs apply to both the overview and list only after Query', async () => {
    await renderPage()
    await screen.findByText('Initial upstream failure')
    fireEvent.click(screen.getByRole('button', { name: 'More filters' }))
    const status = screen.getByLabelText('Status code')
    fireEvent.change(status, { target: { value: '5xx' } })
    expect(status).toHaveValue('')
    fireEvent.change(status, { target: { value: ' 502 ' } })
    fireEvent.change(screen.getByLabelText('Error code'), {
      target: { value: ' network ' },
    })
    expect(summaryRequests).toHaveBeenCalledTimes(1)
    expect(listRequests).toHaveBeenCalledTimes(1)
    fireEvent.click(screen.getByRole('button', { name: 'Query' }))
    await screen.findByText('Focused failure')
    for (const requests of [listRequests, summaryRequests]) {
      expect(requests).toHaveBeenLastCalledWith(
        expect.objectContaining({ status_code: '502', error_code: 'network' })
      )
    }
  })

  test('changing the interface language updates counts without repeating the query', async () => {
    await renderPage()
    await screen.findByText('Distinct request IDs')
    try {
      for (const language of [
        'zhCN',
        'zhTW',
        'fr',
        'ja',
        'ru',
        'vi',
        'en',
        'invalid_locale!',
      ]) {
        await act(async () => {
          await i18next.changeLanguage(language)
        })
        const expected = formatNumber(1101, toIntlLocale(language))
        expect(
          screen.getByText(expected, { normalizer: (value) => value })
        ).toBeVisible()
      }
      expect(summaryRequests).toHaveBeenCalledTimes(1)
    } finally {
      await act(async () => {
        await i18next.changeLanguage('en')
      })
    }
  })

  test('exporting a peak uses the displayed list range and submitted filters', async () => {
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(
      () => undefined
    )
    vi.stubGlobal(
      'URL',
      class extends URL {
        static createObjectURL = () => 'blob:export'
        static revokeObjectURL = vi.fn()
      }
    )
    try {
      await renderPage()
      fireEvent.click(await screen.findByRole('button', { name: /Peak/ }))
      await screen.findByText('List filter')
      fireEvent.change(screen.getByLabelText('Request ID'), {
        target: { value: 'unsent' },
      })
      fireEvent.click(screen.getByRole('button', { name: 'Export CSV' }))
      await waitFor(() =>
        expect(exportRequests).toHaveBeenCalledWith({
          start_timestamp: 110,
          end_timestamp: 119,
        })
      )
    } finally {
      vi.unstubAllGlobals()
    }
  })

  test('the overview counts the entire range and selecting an error resets only list pagination', async () => {
    await renderPage()
    expect(await screen.findByText('1,200')).toBeVisible()
    expect(screen.getByText('1,101')).toBeVisible()
    expect(screen.getByText('Distinct client UIDs')).toBeVisible()
    expect(summaryRequests).toHaveBeenCalledWith({
      start_timestamp: expect.any(Number),
      end_timestamp: expect.any(Number),
    })
    fireEvent.click(screen.getByRole('button', { name: 'Next' }))
    await waitFor(() =>
      expect(listRequests).toHaveBeenLastCalledWith(
        expect.objectContaining({ p: 2 })
      )
    )
    const error = screen.getByRole('button', { name: /network/ })
    fireEvent.click(error)
    await waitFor(() =>
      expect(listRequests).toHaveBeenLastCalledWith(
        expect.objectContaining({
          p: 1,
          status_code: '502',
          error_code: 'network',
        })
      )
    )
    expect(error).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByText('1,200')).toBeVisible()
    fireEvent.click(screen.getByRole('button', { name: /No error code/ }))
    await waitFor(() =>
      expect(listRequests).toHaveBeenLastCalledWith(
        expect.objectContaining({ status_code: '429', error_code: '<nil>' })
      )
    )
    expect(await screen.findByText('Focused failure')).toBeVisible()
    fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }))
    expect(await screen.findByText('Initial upstream failure')).toBeVisible()
    expect(screen.queryByText('List filter')).toBeNull()
    expect(summaryRequests).toHaveBeenCalledTimes(1)
  })

  test('selecting a peak, a channel or a model shows the matching logs and Query restores the full scope', async () => {
    await renderPage()
    fireEvent.click(await screen.findByRole('button', { name: /Peak/ }))
    await waitFor(() =>
      expect(listRequests).toHaveBeenLastCalledWith(
        expect.objectContaining({ start_timestamp: 110, end_timestamp: 119 })
      )
    )
    fireEvent.click(screen.getByRole('button', { name: /No channel assigned/ }))
    await waitFor(() =>
      expect(listRequests).toHaveBeenLastCalledWith(
        expect.objectContaining({ no_channel: 'true' })
      )
    )
    fireEvent.click(screen.getByRole('button', { name: /Main upstream/ }))
    await waitFor(() =>
      expect(listRequests).toHaveBeenLastCalledWith(
        expect.objectContaining({ channel: 9 })
      )
    )
    fireEvent.click(screen.getByRole('tab', { name: 'Models' }))
    fireEvent.click(await screen.findByRole('button', { name: /test-model/ }))
    await waitFor(() =>
      expect(listRequests).toHaveBeenLastCalledWith(
        expect.objectContaining({ model_name: 'test-model' })
      )
    )
    const query = screen.getByRole('button', { name: 'Query' })
    await waitFor(() => expect(query).toBeEnabled())
    fireEvent.click(query)
    await waitFor(() => expect(summaryRequests).toHaveBeenCalledTimes(2))
    expect(screen.queryByText('List filter')).toBeNull()
    expect(listRequests).toHaveBeenLastCalledWith(
      expect.not.objectContaining({ model_name: expect.anything() })
    )
  })

  test('overview failures keep the list usable and a retry can display an empty result', async () => {
    summaryResponse = { success: false, message: 'Unavailable' }
    await renderPage()
    expect(
      await screen.findByText('Could not load error overview')
    ).toBeVisible()
    expect(await screen.findByText('Initial upstream failure')).toBeVisible()
    summaryResponse = {
      success: true,
      data: {
        ...overview,
        total: 0,
        requests: 0,
        trend: [0],
        top_errors: [],
        top_channels: [],
        top_models: [],
      },
    }
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByText('Distinct request IDs')).toBeVisible()
    expect(screen.queryByText('Error trend')).toBeNull()
  })

  test('the overview can collapse while totals and the error list remain visible', async () => {
    await renderPage()
    const toggle = await screen.findByRole('button', { name: 'Error overview' })
    expect(toggle).toHaveAttribute('aria-expanded', 'true')
    fireEvent.click(toggle)
    expect(toggle).toHaveAttribute('aria-expanded', 'false')
    await waitFor(() =>
      expect(screen.queryByRole('button', { name: /network/ })).toBeNull()
    )
    expect(screen.getByText('1,200')).toBeVisible()
    expect(screen.getByText('Initial upstream failure')).toBeVisible()
  })
})
