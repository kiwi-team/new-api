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
import { render, screen, waitFor, fireEvent } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { RequestDebug } from '..'

it('previews the uploaded JSON on the chosen channel, reads a field, and can return to pasted input', async () => {
  const data = {
    id: 'a',
    channel_id: 7,
    channel_name: 'Gemini',
    model: 'gemini',
    path: '/models/gemini:generateContent',
    bytes: 41000,
    created_at: '2026-11-23T01:00:00Z',
  }
  let saved = false
  vi.spyOn(api, 'get').mockImplementation(async (path, config) => {
    if (path.endsWith('request-preview-channels')) {
      return { data: { success: true, data: [{ id: 7, name: 'Gemini' }] } }
    }
    if (path.endsWith('/request-previews')) {
      return { data: { success: true, data: saved ? [data] : [] } }
    }
    return {
      data: {
        success: true,
        data: (config?.params as { pointer?: string } | undefined)?.pointer
          ? { text: '0', abbreviated: false }
          : { text: '"contents"  [40000 bytes]', abbreviated: true },
      },
    }
  })
  const post = vi.spyOn(api, 'post').mockImplementation(async () => {
    saved = true
    return { data: { success: true, data } }
  })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={client}>
      <RequestDebug />
    </QueryClientProvider>
  )
  const submit = screen.getByRole('button', { name: 'Preview request' })
  expect(submit).toBeDisabled()
  await user.click(screen.getByRole('combobox', { name: 'Channel' }))
  await user.click(await screen.findByRole('option', { name: 'Gemini (#7)' }))
  const textarea = screen.getByRole('textbox', { name: 'Request body' })
  fireEvent.change(textarea, { target: { value: '{"model":"pasted"}' } })
  const file = new File(['{"model":"uploaded"}'], 'draft.json', {
    type: 'application/json',
  })
  await user.upload(screen.getByLabelText('Upload JSON file'), file)
  expect(textarea).toBeDisabled()
  await user.click(submit)
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith(
      '/api/debug/request-previews/channel/7',
      file,
      expect.anything()
    )
  )
  expect(await screen.findByText('"contents" [40000 bytes]')).toBeVisible()
  await user.type(
    screen.getByRole('textbox', { name: 'Field path (JSON Pointer)' }),
    '/generationConfig/temperature'
  )
  await user.click(screen.getByRole('button', { name: 'View' }))
  expect(await screen.findByText('0')).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Clear' }))
  expect(textarea).toBeEnabled()
  expect(textarea).toHaveValue('{"model":"pasted"}')
})

it('shows conversion failures without adding a successful preview', async () => {
  vi.spyOn(api, 'get').mockImplementation(async (path) => ({
    data: {
      success: true,
      data: path.endsWith('request-preview-channels')
        ? [{ id: 1, name: 'Claude' }]
        : [],
    },
  }))
  vi.spyOn(api, 'post').mockResolvedValue({
    data: { success: false, message: 'model is required' },
  })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={client}>
      <RequestDebug />
    </QueryClientProvider>
  )
  await user.click(screen.getByRole('combobox', { name: 'Channel' }))
  await user.click(await screen.findByRole('option', { name: 'Claude (#1)' }))
  fireEvent.change(screen.getByRole('textbox', { name: 'Request body' }), {
    target: { value: '{}' },
  })
  await user.click(screen.getByRole('button', { name: 'Preview request' }))
  expect(await screen.findByRole('alert')).toHaveTextContent(
    'model is required'
  )
  expect(screen.getByText('No previews yet')).toBeVisible()
})
