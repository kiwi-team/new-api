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
import { createHash } from 'node:crypto'

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { PriceCredentialsDialog } from '../price-credentials-dialog'

const { requestVerification } = vi.hoisted(() => ({
  requestVerification: vi.fn(),
}))
vi.mock('@/features/auth/secure-verification', () => ({
  useSecureVerification: () => ({
    requestVerification,
    dialogProps: { state: { phase: 'idle' } },
  }),
  SecureVerificationDialog: () => null,
}))

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  requestVerification.mockReset()
})
const registration = {
  source_site_id: 'source-a',
  token_sha256: 'a'.repeat(64),
  allowed_ips: [],
  scope: 'price',
}

it('generates a token after verification and copies the receiver registration', async () => {
  const user = userEvent.setup()
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: { version: 'v1', configured: false } },
  })
  const post = vi.spyOn(api, 'post').mockResolvedValue({
    data: {
      success: true,
      data: { configured: true, version: 'v2', registration },
    },
  })
  requestVerification
    .mockResolvedValueOnce(null)
    .mockResolvedValueOnce({ proof_token: 'proof' })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <PriceCredentialsDialog
        environment={{
          id: 6,
          name: 'Site B',
          api_url: 'https://b.example',
          new_api_user: '',
          status: 1,
        }}
        onClose={() => {}}
      />
    </QueryClientProvider>
  )
  const generate = await screen.findByRole('button', {
    name: 'Generate price sync token',
  })
  await user.click(generate)
  expect(post).not.toHaveBeenCalled()
  await user.click(generate)
  await user.click(
    await screen.findByRole('button', { name: 'Copy receiver configuration' })
  )
  expect(requestVerification).toHaveBeenCalledWith({
    scope: 'pricing.credential.manage',
    context: { environment_id: 6, change_hash: 'v1' },
  })
  expect(post).toHaveBeenCalledWith(
    '/api/sync/environments/6/price-token',
    { version: 'v1' },
    { headers: { 'X-Security-Proof': 'proof' } }
  )
  expect(JSON.parse(await navigator.clipboard.readText())).toEqual([
    registration,
  ])
  expect(
    screen.getByRole('button', { name: 'Replace price sync token' })
  ).toBeVisible()
})

it('binds the receiving authorization proof to the version and exact edited IP list', async () => {
  const user = userEvent.setup()
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: { version: 'v1', registrations: [] } },
  })
  const grant = { ...registration, allowed_ips: ['203.0.113.8'] }
  const put = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { version: 'v2', registrations: [grant] } },
  })
  requestVerification.mockResolvedValue({ proof_token: 'proof' })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <PriceCredentialsDialog onClose={() => {}} />
    </QueryClientProvider>
  )
  const editor = await screen.findByRole('textbox', {
    name: 'Incoming price authorizations',
  })
  const contents = JSON.stringify([grant])
  fireEvent.input(editor, { target: { value: contents } })
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(put).toHaveBeenCalledWith(
      '/api/sync/price-authorizations',
      { version: 'v1', contents },
      { headers: { 'X-Security-Proof': 'proof' } }
    )
  )
  expect(requestVerification).toHaveBeenCalledWith({
    scope: 'pricing.credential.manage',
    context: {
      environment_id: 0,
      change_hash: createHash('sha256').update(`v1\n${contents}`).digest('hex'),
    },
  })
})
