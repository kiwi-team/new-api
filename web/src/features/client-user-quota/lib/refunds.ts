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
import { z } from 'zod'

import { api } from '@/lib/api'
import { formatUSD, getCurrencyDisplay } from '@/lib/currency'
import dayjs from '@/lib/dayjs'
import { requireServerSuccess } from '@/lib/server-error-message'

export type Refund = {
  id: number
  refund_no: string
  project_name: string
  plan_id: number
  refund_quota: number
  operator_id: number
  reason: string
  created_at: number
  operated_at: number
  logged_at: number
}

export const refundSchema = z.object({
  allocation_id: z.number().int().nonnegative(),
  amount_usd: z
    .string()
    .trim()
    .regex(/^[0-9]{1,12}(\.[0-9]{1,6})?$/)
    .refine((value) => Number(value) > 0),
  reason: z.string().trim().min(1).max(500),
})
export type RefundForm = z.infer<typeof refundSchema>
export type RefundRequest = RefundForm & { uid: string; created_at: number }
type RefundPreview = {
  refund: Refund
  monthly_used: number
  scope_used: number
}
type Response<T> = { success: boolean; data: T }
const base = '/api/admin/uid-refunds'

export function refundUSD(units: number) {
  return formatUSD(units / getCurrencyDisplay().config.quotaPerUnit, {
    digitsLarge: 6,
    digitsSmall: 6,
  })
}

// DateTimePicker displays local clock fields. Use the billing clock for
// those fields even when the operator is in a different time zone.
export function billingTime(seconds: number) {
  return new Date((seconds + 8 * 3600) * 1000)
    .toISOString()
    .slice(0, 19)
    .replace('T', ' ')
}

export function refundPreset(preset: 'today' | 'yesterday' | 'lastMonday') {
  const date = dayjs(billingTime(Math.floor(Date.now() / 1000)))
  if (preset === 'yesterday') return date.subtract(1, 'day').toDate()
  if (preset === 'lastMonday') {
    return date.subtract(7 + ((date.day() + 6) % 7), 'day').toDate()
  }
  return date.toDate()
}

export function refundTimestamp(date: Date) {
  return Date.parse(`${dayjs(date).format('YYYY-MM-DDTHH:mm:ss')}+08:00`) / 1000
}

export async function refundHistory(uid: string, page: number) {
  const result = await api.get<Response<Refund[]>>(`${base}/history`, {
    params: { uid, p: page + 1, page_size: 50 },
  })
  return requireServerSuccess(result.data).data
}

export async function previewRefund(request: RefundRequest) {
  const result = await api.post<Response<RefundPreview>>(
    `${base}/preview`,
    request
  )
  const preview = requireServerSuccess(result.data).data
  return {
    preview,
    request: { ...request, refund_no: preview.refund.refund_no },
  }
}

export async function commitRefund(
  request: RefundRequest & { refund_no: string }
) {
  const result = await api.post<Response<{ log_pending: boolean }>>(
    `${base}/commit`,
    request
  )
  return requireServerSuccess(result.data).data
}
