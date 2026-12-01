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
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import { StoredOptionsSection } from '../stored-options-section'

test('searches stored values and writes the selected key, including an empty value', async () => {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const url = '/api/option/records'
  const key = 'sample.key'
  const post = vi.spyOn(api, 'post').mockImplementation(async (path) => {
    if (path === url) return { data: { success: true } }
    return {
      data: {
        success: true,
        data: {
          page: 1,
          total: 1,
          items: [
            { key, value: 'old value', read_only: false, can_delete: true },
          ],
        },
      },
    }
  })
  const put = vi
    .spyOn(api, 'put')
    .mockResolvedValue({ data: { success: true } })
  const remove = vi
    .spyOn(api, 'delete')
    .mockResolvedValue({ data: { success: true } })
  render(
    <QueryClientProvider client={client}>
      <StoredOptionsSection />
    </QueryClientProvider>
  )
  const user = userEvent.setup()
  await screen.findByText(key)
  fireEvent.change(screen.getByRole('searchbox'), {
    target: { value: 'old value' },
  })
  await user.click(screen.getByRole('button', { name: 'Search' }))
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith(
      `${url}/search`,
      { keyword: 'old value' },
      expect.anything()
    )
  )
  await user.click(screen.getByRole('button', { name: 'Add configuration' }))
  const create = screen.getByRole('dialog')
  await user.type(within(create).getByLabelText('Configuration key'), 'new/key')
  await user.click(within(create).getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith(url, { key: 'new/key', value: '' })
  )
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  const edit = screen.getByRole('dialog')
  await user.clear(within(edit).getByLabelText('Value'))
  await user.click(within(edit).getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(put).toHaveBeenCalledWith(url, { key, value: '' }))
  await user.click(screen.getByRole('button', { name: 'Actions' }))
  await user.click(screen.getByRole('menuitem', { name: 'Delete' }))
  const confirm = screen.getByRole('alertdialog')
  expect(within(confirm).getByText(/sample\.key/)).toBeVisible()
  expect(remove).not.toHaveBeenCalled()
  await user.click(within(confirm).getByRole('button', { name: 'Delete' }))
  await waitFor(() =>
    expect(remove).toHaveBeenCalledWith(url, { data: { key } })
  )
  client.clear()
})
