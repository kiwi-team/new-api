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
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { ChannelControls } from '../channel-controls'

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

it('waits for manual pause confirmation, prevents duplicate submissions and displays the committed status', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        scope: 'alert.manage',
        methods: [{ method: 'session', available: true }],
        oauth_providers: [],
        password_encryption_enabled: false,
      },
    },
  })
  vi.spyOn(api, 'post').mockResolvedValue({
    data: {
      success: true,
      data: {
        proof_token: 'test-proof',
        expires_at: Math.floor(Date.now() / 1000) + 60,
        scope: 'alert.manage',
        method: 'session',
      },
    },
  })
  let paused = false
  let commits = 0
  let finishWait: (() => void) | undefined
  const request = vi.spyOn(api, 'request').mockImplementation(async (input) => {
    if (input.url === '/api/alerts/channel-models') {
      return {
        data: { success: true, data: [{ id: 49, name: 'Test channel' }] },
      }
    }
    if (input.url === '/api/alerts/channels/49/models') {
      return {
        data: {
          success: true,
          data: {
            name: 'Test channel',
            models: ['model-a'],
            config_version: 'v1',
            controls: paused
              ? [{ model_key: 'model-a', manual_paused: true, revision: 1 }]
              : [],
            holds: [],
          },
        },
      }
    }
    if (input.url !== '/api/alerts/channels/49/models/control') {
      throw new Error('Unexpected request')
    }
    if ((input.data as { preview?: boolean }).preview) {
      return {
        data: {
          success: true,
          data: { verification_context: { operation: 'save' } },
        },
      }
    }
    commits++
    if (commits === 1) {
      await new Promise<void>((resolve) => {
        finishWait = resolve
      })
      return { data: { success: false, message: 'Connection interrupted' } }
    }
    paused = true
    return { data: { success: true, data: null } }
  })
  const user = userEvent.setup()
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  render(
    <QueryClientProvider client={client}>
      <ChannelControls />
    </QueryClientProvider>
  )
  await user.click(await screen.findByRole('button', { name: 'Manage models' }))
  await user.click(await screen.findByRole('button', { name: 'Pause' }))
  const confirm = within(
    await screen.findByRole('alertdialog', {
      name: 'Change model availability',
    })
  )
  expect(
    confirm.getByText(
      /up to 30 seconds.*Manually pausing a model takes at least 30 seconds/
    )
  ).toBeVisible()
  await user.click(confirm.getByRole('button', { name: 'Pause' }))
  await waitFor(() => expect(commits).toBe(1))
  const updating = confirm.getByRole('button', { name: 'Updating...' })
  expect(updating).toBeDisabled()
  expect(confirm.getByRole('button', { name: 'Cancel' })).toBeDisabled()
  await user.click(updating)
  expect(commits).toBe(1)
  expect(request).toHaveBeenCalledWith(
    expect.objectContaining({
      url: '/api/alerts/channels/49/models/control',
      data: {
        model: 'model-a',
        paused: true,
        expected_revision: 0,
        config_version: 'v1',
      },
      headers: { 'X-Security-Proof': 'test-proof' },
    })
  )
  finishWait?.()
  expect(await confirm.findByRole('alert')).toHaveTextContent(
    'Connection interrupted'
  )
  await user.click(confirm.getByRole('button', { name: 'Pause' }))
  await waitFor(() =>
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
  )
  const row = await screen.findByRole('row', { name: /model-a Paused/ })
  await user.click(within(row).getByRole('button', { name: 'Resume' }))
  const resume = within(
    await screen.findByRole('alertdialog', {
      name: 'Change model availability',
    })
  )
  expect(resume.queryByText(/at least 30 seconds/)).not.toBeInTheDocument()
  expect(resume.getByRole('button', { name: 'Resume' })).toBeEnabled()
  client.clear()
})
