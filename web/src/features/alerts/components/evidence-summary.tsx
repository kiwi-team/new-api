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
import { useTranslation } from 'react-i18next'
import { z } from 'zod'

import { StaticDataTable } from '@/components/data-table'
import { Badge } from '@/components/ui/badge'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber } from '@/lib/format'

import { formatAlertMoney } from '../lib/event-summary'
import { alertLabel } from '../lib/labels'
import { formatAlertMetricValue, isPercentageMetric } from '../lib/rule-form'
import type { RuleSpec } from '../types'

const quantity = z.string().regex(/^-?[0-9]+$/)
const usage = z.object({
  token_id: z.number(),
  token_name: z.string(),
  quota: quantity,
  requests: quantity,
  input_tokens: quantity,
  output_tokens: quantity,
  cached_tokens: quantity,
  cache_write_5m_tokens: quantity,
  cache_write_1h_tokens: quantity,
})
const evidenceSchema = z.object({
  measurement: z.object({
    value: quantity,
    samples: quantity,
    status: z.string(),
    reason: z.string().optional(),
    window_start: z.number(),
    window_end: z.number(),
    request_ids: z.array(z.string()).nullable(),
    traffic: z
      .object({
        count: quantity,
        baseline_scaled: quantity,
        change_bps: quantity,
        baseline_start: z.number(),
        baseline_end: z.number(),
        frozen: z.boolean(),
      })
      .optional(),
    report: z
      .object({
        totals: usage,
        keys: z.array(usage),
        backfill: z.boolean(),
        first_partial: z.boolean(),
        source_status: z.string(),
        source_reason: z.string(),
      })
      .optional(),
  }),
})

// Large int64 counters stay exact. The shared formatter handles ordinary values;
// counters outside JavaScript's safe range retain the server's decimal text.
export function EvidenceSummary(props: { evidence: string; config: RuleSpec }) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const date = new Intl.DateTimeFormat(locale, {
    dateStyle: 'short',
    timeStyle: 'medium',
  })
  let decoded: unknown
  try {
    decoded = JSON.parse(props.evidence)
  } catch {
    return null
  }
  const parsed = evidenceSchema.safeParse(decoded)
  if (!parsed.success) return null
  const m = parsed.data.measurement
  const number = (value: string) =>
    Number.isSafeInteger(Number(value))
      ? formatNumber(Number(value), locale)
      : value
  const amount = (value: string) => {
    return formatAlertMoney(value, locale, props.config.quota_unit || undefined)
  }
  let value = ['spend_net', 'balance_remaining'].includes(
    props.config.condition.metric
  )
    ? amount(m.value)
    : number(m.value)
  if (isPercentageMetric(props.config.condition.metric)) {
    value = formatAlertMetricValue(
      props.config.condition.metric,
      m.value,
      locale,
      m
    )
  }
  return (
    <section className='space-y-3 text-sm'>
      <div className='flex flex-wrap items-center gap-3'>
        <Badge variant='outline'>{alertLabel(m.status, t)}</Badge>
        {m.reason && <span>{alertLabel(m.reason, t)}</span>}
        <span>
          {alertLabel(props.config.condition.metric, t)}: {value}
        </span>
        <span>
          {t('Valid samples')}: {number(m.samples)}
        </span>
      </div>
      {m.traffic &&
        props.config.condition.metric === 'request_volume_change' && (
          <div className='space-y-1'>
            <p>
              {t('Started calls')}: {number(m.traffic.count)}
            </p>
            <p>
              {t('Baseline calls per window')}:{' '}
              {new Intl.NumberFormat(locale, {
                maximumFractionDigits: 4,
              }).format(Number(m.traffic.baseline_scaled) / 10000)}
            </p>
            <p>
              {t('Change direction')}:{' '}
              {t(
                props.config.condition.change_direction === 'increase'
                  ? 'Increase'
                  : 'Decrease'
              )}
            </p>
            {m.traffic.baseline_start > 0 && (
              <p>
                {t('Historical average')}:{' '}
                {date.format(m.traffic.baseline_start)} –{' '}
                {date.format(m.traffic.baseline_end)}
              </p>
            )}
            {m.traffic.frozen && (
              <p className='text-muted-foreground'>
                {t(
                  'Recovery uses the baseline frozen when the alert condition first matched.'
                )}
              </p>
            )}
          </div>
        )}
      <p>
        {new Intl.DateTimeFormat(locale, {
          dateStyle: 'short',
          timeStyle: 'medium',
        }).format(m.window_start)}{' '}
        –{' '}
        {new Intl.DateTimeFormat(locale, {
          dateStyle: 'short',
          timeStyle: 'medium',
        }).format(m.window_end)}
      </p>
      {(m.request_ids ?? []).length > 0 && (
        <p className='break-all'>
          {t('Example request IDs')}: {m.request_ids?.join(', ')}
        </p>
      )}
      {m.report && (
        <>
          {(m.report.backfill || m.report.first_partial) && (
            <p>
              {t(
                m.report.backfill ? 'Backfilled report' : 'First partial period'
              )}
            </p>
          )}
          <StaticDataTable
            data={[
              { ...m.report.totals, token_name: t('Total') },
              ...m.report.keys,
            ]}
            getRowKey={(row, index) => `${index}:${row.token_id}`}
            columns={[
              {
                id: 'key',
                header: t('API Keys'),
                cell: (row) =>
                  row.token_name ||
                  (row.token_id === 0 ? t('No API key') : t('Deleted API key')),
              },
              {
                id: 'amount',
                header: t('Net spending'),
                cell: (row) => amount(row.quota),
              },
              {
                id: 'requests',
                header: t('Request count'),
                cell: (row) => number(row.requests),
              },
              {
                id: 'input',
                header: t('Input tokens'),
                cell: (row) => number(row.input_tokens),
              },
              {
                id: 'output',
                header: t('Output tokens'),
                cell: (row) => number(row.output_tokens),
              },
              {
                id: 'cache',
                header: t('Cache read tokens'),
                cell: (row) => number(row.cached_tokens),
              },
            ]}
          />
        </>
      )}
    </section>
  )
}
