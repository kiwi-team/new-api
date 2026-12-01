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
import { QueryClientProvider, type QueryClient } from '@tanstack/react-query'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { AxiosError, type AxiosAdapter } from 'axios'
import { toast } from 'sonner'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/http-client'
import { createAppQueryClient } from '@/lib/query-client'
import { useAuthStore } from '@/stores/auth-store'
import { usePricingPreferencesStore } from '@/stores/pricing-preferences-store'

import type { ModelPricingConfig } from '../api'
import { ModelPricingPanel } from '../model-pricing-panel'
import { usePricePublisher } from '../price-publication'
import { pricingOptions } from '../pricing'

const originalAdapter = api.defaults.adapter
let client: QueryClient | undefined

afterEach(() => {
  client?.clear()
  api.defaults.adapter = originalAdapter
  useAuthStore.getState().auth.setUser(null)
  localStorage.clear()
  vi.restoreAllMocks()
})

it.each([200, 400])(
  'shows the backend pricing error once, preserves the draft, and reports a new attempt separately (HTTP %i)',
  async (status) => {
    useAuthStore
      .getState()
      .auth.setUser({ id: 1, username: 'administrator', role: 100 })
    usePricingPreferencesStore.setState({ currency: 'USD' })
    const values = {
      'billing_setting.billing_mode': 'tiered_expr',
      'billing_setting.billing_expr': 'tier("standard", p * 1 + c * 2)',
    }
    const snapshot: ModelPricingConfig = {
      supports_price_publication: status === 400,
      entries: [
        {
          model_name: 'example',
          version: 'v1',
          configured: values,
          effective: values,
        },
      ],
      options: pricingOptions({}),
      empty_version: 'empty',
    }
    const message = 'model_pricing: expression validation failed (1:18)'
    const notify = vi.spyOn(toast, 'error').mockReturnValue('pricing-error')
    const requests: unknown[] = []
    const adapter: AxiosAdapter = async (config) => {
      if (config.url === '/api/sync/pricing-targets') {
        return {
          data: {
            success: true,
            data: [{ id: 8, name: 'Shanghai', ready: true }],
          },
          status: 200,
          statusText: 'OK',
          headers: {},
          config,
        }
      }
      if (
        config.method === 'get' &&
        ['/api/status', '/api/pricing'].includes(config.url ?? '')
      ) {
        const data =
          config.url === '/api/status'
            ? { success: true, data: {} }
            : { success: true, data: [], vendors: [] }
        return { data, status: 200, statusText: 'OK', headers: {}, config }
      }
      if (
        config.method === 'get' &&
        config.url === '/api/option/model_pricing'
      ) {
        return {
          data: { success: true, data: snapshot },
          status: 200,
          statusText: 'OK',
          headers: {},
          config,
        }
      }
      if (
        config.method === 'patch' &&
        config.url === '/api/option/model_pricing'
      ) {
        requests.push(config.data)
        const response = {
          data: { success: false, message },
          status,
          statusText: 'Error',
          headers: {},
          config,
        }
        if (status === 400) {
          throw new AxiosError(
            'Request failed with status code 400',
            'ERR_BAD_REQUEST',
            config,
            undefined,
            response
          )
        }
        return response
      }
      throw new Error(`Unexpected request: ${config.method} ${config.url}`)
    }
    api.defaults.adapter = adapter
    client = createAppQueryClient()
    render(
      <QueryClientProvider client={client}>
        <ModelPricingPanel modelName='example' />
      </QueryClientProvider>
    )
    const user = userEvent.setup()
    const price = await screen.findByRole('textbox', {
      name: 'Input price',
    })
    await user.clear(price)
    await user.type(price, '3')
    const save = screen.getByRole('button', { name: 'Save model prices' })
    await user.click(save)
    if (status === 400) {
      expect(
        await screen.findByRole('checkbox', { name: 'Shanghai' })
      ).toBeChecked()
      await user.click(screen.getByRole('button', { name: /Save and sync/ }))
    }
    await waitFor(() =>
      expect(notify.mock.calls.map(([text]) => text)).toEqual([message])
    )
    expect(await screen.findByRole('alert')).toHaveTextContent(message)
    expect(price).toHaveValue('3')
    await waitFor(() => expect(save).toBeEnabled())
    await user.click(save)
    if (status === 400) {
      expect(
        await screen.findByRole('checkbox', { name: 'Shanghai' })
      ).toBeChecked()
      await user.click(screen.getByRole('button', { name: /Save and sync/ }))
    }
    await waitFor(() =>
      expect(notify.mock.calls.map(([text]) => text)).toEqual([
        message,
        message,
      ])
    )
    expect(requests).toHaveLength(2)
    expect(requests[0]).toContain('p * 3')
    if (status === 400) {
      const sent = JSON.parse(String(requests[0]))
      expect(sent.publish).toEqual({
        request_id: expect.any(String),
        environment_ids: [8],
      })
      expect(JSON.parse(String(requests[1])).publish).toEqual(sent.publish)
    }
  }
)

it('confirms only selected price environments, preserves cancellation and permits local saving after a target lookup failure', async () => {
  const persist = vi.fn()
  const user = userEvent.setup()
  let available = true
  api.defaults.adapter = async (config) => {
    expect(config.url).toBe('/api/sync/pricing-targets')
    return {
      config,
      headers: {},
      status: 200,
      statusText: 'OK',
      data: available
        ? {
            success: true,
            data: [
              { id: 1, name: 'Shanghai', ready: true },
              { id: 2, name: 'Singapore', ready: true },
              {
                id: 3,
                name: 'Old site',
                ready: false,
                reason: 'Target HTTPS address is not allowed',
              },
            ],
          }
        : { success: false, message: 'Unavailable' },
    }
  }
  function Editor() {
    const publisher = usePricePublisher()
    return (
      <>
        <button
          type='button'
          onClick={async () => {
            const selection = await publisher.choose({
              models: ['example'],
              intent: 'example/v2',
              deleting: true,
              confirm: true,
            })
            if (selection) persist(selection)
          }}
        >
          Save draft
        </button>
        {publisher.dialog}
      </>
    )
  }
  client = createAppQueryClient()
  render(
    <QueryClientProvider client={client}>
      <Editor />
    </QueryClientProvider>
  )
  const save = screen.getByRole('button', { name: 'Save draft' })
  await user.click(save)
  expect(
    await screen.findByRole('checkbox', { name: 'Shanghai' })
  ).toBeChecked()
  expect(screen.getByRole('checkbox', { name: 'Singapore' })).toBeChecked()
  expect(
    screen.getByRole('checkbox', {
      name: /Old site.*Target HTTPS address is not allowed/,
    })
  ).toHaveAttribute('aria-disabled', 'true')
  await user.click(screen.getByRole('button', { name: 'Cancel' }))
  expect(persist).not.toHaveBeenCalled()
  await user.click(save)
  await user.click(await screen.findByRole('checkbox', { name: 'Shanghai' }))
  await user.click(screen.getByRole('button', { name: /Delete and sync/ }))
  expect(persist).toHaveBeenLastCalledWith({
    environment_ids: [2],
    request_id: expect.any(String),
  })
  available = false
  await user.click(save)
  expect(
    await screen.findByRole('button', { name: /Failed to load environments/ })
  ).toBeVisible()
  expect(screen.getByRole('button', { name: /Delete and sync/ })).toBeDisabled()
  await user.click(screen.getByRole('button', { name: 'Delete locally' }))
  expect(persist).toHaveBeenLastCalledWith({
    environment_ids: [],
    request_id: expect.any(String),
  })
})
