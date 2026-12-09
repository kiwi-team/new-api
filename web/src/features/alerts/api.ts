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

import type {
  AlertRule,
  Catalog,
  ChannelOption,
  Preview,
  RuleSpec,
  TargetInput,
} from './types'

export async function alertRequest<T>(
  path: string,
  method = 'GET',
  data?: unknown,
  proof?: string
): Promise<T> {
  const response = await api.request<{
    success: boolean
    data: T
    message: unknown
  }>({
    url: `/api/alerts/${path}`,
    method,
    data,
    headers: proof ? { 'X-Security-Proof': proof } : undefined,
  })
  return requireServerSuccess(response.data).data
}
export const getAlertCatalog = () => alertRequest<Catalog>('catalog')
export const getAlertChannels = () =>
  alertRequest<ChannelOption[]>('channel-models')
export function previewRule(config: RuleSpec, owner: number, rule?: AlertRule) {
  return alertRequest<Preview>('rules/preview', 'POST', {
    config,
    owner_user_id: owner,
    rule_id: rule?.id ?? 0,
    expected_revision: rule?.revision ?? 0,
  })
}
export function saveRule(
  preview: Preview,
  owner: number,
  rule?: AlertRule,
  proof?: string
) {
  return alertRequest<AlertRule>(
    rule ? `rules/${rule.id}` : 'rules',
    rule ? 'PATCH' : 'POST',
    {
      config: preview.config,
      owner_user_id: owner,
      expected_revision: rule?.revision ?? 0,
    },
    proof
  )
}
export function saveTarget(input: TargetInput, id?: number, owner?: number) {
  return alertRequest(
    `targets${id ? `/${id}` : ''}${owner !== undefined ? `?owner_user_id=${owner}` : ''}`,
    id ? 'PATCH' : 'POST',
    input
  )
}

export const historyTables = [
  'alert_observations',
  'alert_metric_minutes',
  'alert_coverage_minutes',
  'alert_event_evidence',
  'alert_delivery_summaries',
] as const
export type AlertPolicy = {
  revision: number
  mode: 'off' | 'observe' | 'notify' | 'actions'
  isolated_log_storage: boolean
  retention_hours: number
  cleanup_interval_minutes: number
  sample_channel_ids: number[] | null
  sample_bps: number
}
