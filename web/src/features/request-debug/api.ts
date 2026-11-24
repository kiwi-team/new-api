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
import { api } from '@/lib/api'
import { requireServerSuccess } from '@/lib/server-error-message'

export interface PreviewRecord {
  id: string
  channel_id: number
  channel_name: string
  model: string
  path: string
  bytes: number
  created_at: string
}

type Result<T> = { success: boolean; data: T; message?: string }
const endpoint = '/api/debug/request-previews'

export async function listPreviewChannels() {
  const response = await api.get<Result<{ id: number; name: string }[]>>(
    '/api/debug/request-preview-channels'
  )
  return requireServerSuccess(response.data).data.map((channel) => ({
    value: String(channel.id),
    label: `${channel.name} (#${channel.id})`,
  }))
}

export async function listPreviews() {
  const response = await api.get<Result<PreviewRecord[]>>(endpoint)
  return requireServerSuccess(response.data).data
}

export async function createPreview(input: { channel: string; body: Blob }) {
  const response = await api.post<Result<PreviewRecord>>(
    `${endpoint}/channel/${input.channel}`,
    input.body,
    { headers: { 'Content-Type': 'application/json' } }
  )
  return requireServerSuccess(response.data).data
}

export async function readPreview(id: string, pointer: string) {
  const response = await api.get<
    Result<{ text: string; abbreviated: boolean }>
  >(`${endpoint}/${id}`, { params: { pointer } })
  return requireServerSuccess(response.data).data
}

export async function downloadPreview(id: string) {
  const response = await api.get<Blob>(`${endpoint}/${id}/body`, {
    responseType: 'blob',
  })
  const url = URL.createObjectURL(response.data)
  const link = document.createElement('a')
  link.href = url
  link.download = `upstream-${id}.json`
  link.click()
  URL.revokeObjectURL(url)
}
