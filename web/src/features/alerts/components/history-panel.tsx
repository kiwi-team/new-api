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
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { StaticDataTable } from '@/components/data-table'
import { DateTimePicker } from '@/components/datetime-picker'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'
import { toIntlLocale } from '@/i18n/languages'
import { getServerErrorMessage } from '@/lib/server-error-message'

import { alertRequest, historyTables } from '../api'
import { alertLabel } from '../lib/labels'

type CleanupTask = {
  id: string
  kind: string
  scope: string
  start_at: number
  end_at: number
  status: string
  removed: number
  target: number
  error?: string
  created_at: number
  started_at?: number
  finished_at?: number
}
type HistoryStatus = {
  tasks: CleanupTask[]
  gaps?: { start_at: number; end_at: number; reason: string }[]
  gaps_incomplete?: boolean
  next_run_at: number
  skipped?: number
  expiry_lag_ms?: Record<string, number>
  last_cleaned_at?: Record<string, number>
}
export function AlertHistoryPanel() {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const client = useQueryClient()
  const [start, setStart] = useState<Date>()
  const [end, setEnd] = useState<Date>()
  const [confirm, setConfirm] = useState(false)
  const [requestID, setRequestID] = useState('')
  const status = useQuery({
    queryKey: ['alerts', 'history'],
    queryFn: () => alertRequest<HistoryStatus>('history'),
    refetchInterval: 30000,
  })
  const clean = useMutation({
    mutationFn: () =>
      alertRequest<CleanupTask>('history/cleanup', 'POST', {
        request_id: requestID,
        start: start?.toISOString(),
        end: end?.toISOString(),
      }),
    onSuccess: () => {
      setConfirm(false)
      setRequestID('')
      setStart(undefined)
      setEnd(undefined)
      void client.invalidateQueries({ queryKey: ['alerts', 'history'] })
    },
  })
  const date = (ms: number) =>
    ms > 0 && Number.isFinite(new Date(ms).getTime())
      ? new Date(ms).toLocaleString(locale)
      : '—'
  if (status.isPending) return <LoadingState />
  if (status.isError) {
    return <ErrorState onRetry={() => void status.refetch()} />
  }
  const valid = !!start && !!end && start < end
  const minutesStart = start ? Math.ceil(start.getTime() / 60000) * 60000 : 0
  const minutesEnd = end ? Math.floor(end.getTime() / 60000) * 60000 : 0
  return (
    <div className='space-y-4'>
      <p>
        {t('Next scheduled cleanup')} · {date(status.data.next_run_at)}
      </p>
      <p>
        {t('Skipped cleanups')} · {status.data.skipped ?? '—'}
      </p>
      <StaticDataTable
        data={[...historyTables]}
        getRowKey={(row) => row}
        columns={[
          { id: 'table', header: t('Table'), cell: (row) => row },
          {
            id: 'lag',
            header: t('Expiry cleanup lag'),
            cell: (row) => {
              const lag = status.data.expiry_lag_ms?.[row]
              return lag === undefined
                ? '—'
                : `${Math.ceil(lag / 1000).toLocaleString(locale)} s`
            },
          },
          {
            id: 'cleaned',
            header: t('Last cleanup'),
            cell: (row) => date(status.data.last_cleaned_at?.[row] ?? 0),
          },
        ]}
      />
      <section className='space-y-2'>
        <h3>{t('Delete history by time range')}</h3>
        <p className='text-muted-foreground text-sm'>
          {Intl.DateTimeFormat().resolvedOptions().timeZone} ·{' '}
          {t(
            'The end time is excluded. Minute data is deleted only for complete minutes.'
          )}
        </p>
        <div className='flex flex-wrap gap-2'>
          <DateTimePicker
            value={start}
            onChange={(value) => {
              setStart(value)
              setRequestID('')
            }}
            placeholder={t('Start time')}
          />
          <DateTimePicker
            value={end}
            onChange={(value) => {
              setEnd(value)
              setRequestID('')
            }}
            placeholder={t('End time')}
          />
          <Button
            disabled={!valid}
            variant='destructive'
            onClick={() => {
              if (!requestID) {
                setRequestID(
                  Array.from(crypto.getRandomValues(new Uint8Array(16)), (n) =>
                    n.toString(16).padStart(2, '0')
                  ).join('')
                )
              }
              clean.reset()
              setConfirm(true)
            }}
          >
            {t('Delete')}
          </Button>
        </div>
      </section>
      <StaticDataTable
        data={status.data.tasks ?? []}
        getRowKey={(r) => r.id}
        columns={[
          {
            id: 'scope',
            header: t('Scope'),
            cell: (r) => (r.scope === 'total' ? t('Total') : r.scope),
          },
          { id: 'kind', header: t('Type'), cell: (r) => alertLabel(r.kind, t) },
          {
            id: 'created',
            header: t('Created at'),
            cell: (r) => date(r.created_at),
          },
          {
            id: 'start',
            header: t('Start time'),
            cell: (r) => date(r.start_at),
          },
          {
            id: 'end',
            header: t('End time'),
            cell: (r) => (r.kind === 'capacity' ? '—' : date(r.end_at)),
          },
          {
            id: 'elapsed',
            header: t('Duration'),
            cell: (r) =>
              r.started_at
                ? `${Math.max(0, ((r.finished_at || Date.now()) - r.started_at) / 1000).toLocaleString(locale, { maximumFractionDigits: 1 })} s`
                : '—',
          },
          {
            id: 'progress',
            header: t('Progress'),
            cell: (r) =>
              r.target > 0 ? `${r.removed} / ${r.target}` : r.removed,
          },
          {
            id: 'status',
            header: t('Status'),
            cell: (r) => {
              const reason =
                r.error === 'capacity_cleanup_retired'
                  ? t('Capacity-based cleanup has been retired.')
                  : r.error
              return [alertLabel(r.status, t), reason]
                .filter(Boolean)
                .join(' · ')
            },
          },
        ]}
        emptyContent={t('No data')}
      />
      <section className='space-y-2'>
        <h3>{t('Known coverage gaps')}</h3>
        {status.data.gaps_incomplete && (
          <p className='text-muted-foreground text-sm'>
            {t('Some coverage gap records could not be loaded.')}
          </p>
        )}
        <StaticDataTable
          data={status.data.gaps ?? []}
          getRowKey={(r) => `${r.start_at}-${r.end_at}-${r.reason}`}
          columns={[
            {
              id: 'start',
              header: t('Start time'),
              cell: (r) => date(r.start_at),
            },
            { id: 'end', header: t('End time'), cell: (r) => date(r.end_at) },
            {
              id: 'reason',
              header: t('Reason'),
              cell: (r) => alertLabel(r.reason, t),
            },
          ]}
          emptyContent={t('No data')}
        />
      </section>
      <ConfirmDialog
        open={confirm}
        onOpenChange={(open) => {
          if (!clean.isPending) setConfirm(open)
        }}
        destructive
        isLoading={clean.isPending}
        disabled={!valid}
        handleConfirm={() => clean.mutate()}
        title={t('Delete history by time range')}
        desc={
          <div className='space-y-2'>
            <p>
              {start?.toISOString()} ≤ t &lt; {end?.toISOString()}
            </p>
            <p>
              {t('Complete minutes')} ·{' '}
              {minutesStart < minutesEnd
                ? `${date(minutesStart)} – ${date(minutesEnd)}`
                : '—'}
            </p>
            <p>{historyTables.join(', ')}</p>
            <p>
              {t(
                'This also removes eligible events, closed incidents and finished jobs in the range. Active holds and ongoing work are preserved.'
              )}
            </p>
            {clean.isError && (
              <p role='alert'>{getServerErrorMessage(clean.error)}</p>
            )}
          </div>
        }
      />
    </div>
  )
}
