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
import { useQuery } from '@tanstack/react-query'
import { Activity, ChevronDown, ChevronRight } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from '@/components/ui/collapsible'
import { Progress } from '@/components/ui/progress'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { TrendSparkline } from '@/features/channel-monitor/components/trend-sparkline'
import { toIntlLocale } from '@/i18n/languages'
import dayjs from '@/lib/dayjs'
import { formatNumber } from '@/lib/format'
import { cn } from '@/lib/utils'

import { getErrorLogSummary } from '../api'
import { statusTone } from '../lib'
import type { ErrorLogFilters, ErrorLogFocus } from '../types'

interface OverviewProps {
  filters: ErrorLogFilters
  focus?: ErrorLogFocus
  onFocus: (focus?: ErrorLogFocus) => void
}

export function ErrorLogOverview(props: OverviewProps) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const summary = useQuery({
    queryKey: ['error-logs', 'summary', props.filters],
    queryFn: ({ signal }) => getErrorLogSummary(props.filters, signal),
    staleTime: 30_000,
    retry: false,
    meta: { errorToast: false },
  })

  if (summary.isError) {
    return (
      <ErrorState
        className='min-h-0 gap-2 p-3'
        title={t('Could not load error overview')}
        onRetry={() => void summary.refetch()}
      />
    )
  }
  if (summary.isPending) {
    return (
      <LoadingState className='min-h-20' size='sm' message={t('Loading...')} />
    )
  }

  const data = summary.data
  const stats = [
    { label: t('Error events'), value: data.total },
    { label: t('Distinct request IDs'), value: data.requests },
    { label: t('Distinct client UIDs'), value: data.client_uids },
    { label: t('Channels'), value: data.channels },
    { label: 'HTTP 5xx', value: data.server_errors, color: 'text-destructive' },
    {
      label: 'HTTP 429',
      value: data.rate_limited,
      color: 'text-amber-700 dark:text-amber-400',
    },
  ]
  const peak = Math.max(...data.trend)
  const index = data.trend.indexOf(peak)
  const start = data.start + index * data.bucket_seconds
  const end =
    index === data.trend.length - 1 ? data.end : start + data.bucket_seconds - 1
  const timeFormat = dayjs.unix(data.start).isSame(dayjs.unix(data.end), 'day')
    ? 'HH:mm:ss'
    : 'MM-DD HH:mm'
  const time = (ts: number) => dayjs.unix(ts).format(timeFormat)
  const peakRange = `${time(start)} – ${time(end)}`
  const rankings = [
    {
      id: 'channels',
      title: t('Channels'),
      rows: data.top_channels.map((row) => ({
        label: row.channel_id
          ? `${row.channel_name} #${row.channel_id}`.trim()
          : t('No channel assigned'),
        total: row.total,
        filters: row.channel_id
          ? { channel: row.channel_id }
          : { no_channel: 'true' as const },
      })),
    },
    {
      id: 'models',
      title: t('Models'),
      rows: data.top_models.map((row) => ({
        label: row.model_name,
        total: row.total,
        filters: { model_name: row.model_name },
      })),
    },
  ]
  const focusProps = (label: string, filters: ErrorLogFilters) => {
    const active = props.focus?.label === label
    return {
      'aria-pressed': active,
      onClick: () => props.onFocus(active ? undefined : { label, filters }),
    }
  }

  return (
    <Collapsible
      defaultOpen
      className='min-w-0 rounded-xl border'
      aria-busy={summary.isFetching}
    >
      <div className='flex items-center gap-2 px-3 py-2.5'>
        <dl className='grid min-w-0 flex-1 grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-6'>
          {stats.map((stat) => (
            <div
              key={stat.label}
              className='min-w-0 ps-1 lg:border-l lg:ps-3 lg:first:border-0 lg:first:ps-0'
            >
              <dt className='text-muted-foreground text-xs break-words'>
                {stat.label}
              </dt>
              <dd
                className={cn(
                  'mt-0.5 text-lg font-semibold tabular-nums',
                  stat.value > 0 && stat.color
                )}
              >
                {formatNumber(stat.value, locale)}
              </dd>
            </div>
          ))}
        </dl>
        {data.total > 0 && (
          <CollapsibleTrigger
            render={<Button variant='ghost' size='icon-sm' className='group' />}
            aria-label={t('Error overview')}
          >
            <ChevronDown
              aria-hidden
              className='transition-transform group-aria-expanded:rotate-180'
            />
          </CollapsibleTrigger>
        )}
      </div>
      {data.total > 0 && (
        <CollapsibleContent>
          <div className='grid min-w-0 divide-y border-t lg:grid-cols-[1fr_1.5fr_1fr] lg:divide-x lg:divide-y-0'>
            <div className='min-w-0 space-y-2 p-3'>
              <h3 className='flex h-7 items-center gap-1.5 text-sm font-medium'>
                <Activity
                  className='text-muted-foreground size-4'
                  aria-hidden
                />
                {t('Error trend')}
              </h3>
              <TrendSparkline
                values={data.trend}
                minimumScale={1}
                axisLabels={[time(data.start), time(data.end)]}
              />
              <Button
                variant='secondary'
                size='xs'
                className='w-full justify-between aria-pressed:ring-1'
                {...focusProps(peakRange, {
                  start_timestamp: start,
                  end_timestamp: end,
                })}
              >
                <span>
                  {t('Peak')} · {formatNumber(peak, locale)}
                </span>
                <span className='truncate font-normal'>{peakRange}</span>
                <ChevronRight aria-hidden />
              </Button>
            </div>
            <div className='min-w-0 px-2 py-3'>
              <div className='mb-1 flex h-7 items-center justify-between gap-2 px-2'>
                <h3 className='text-sm font-medium'>{t('Top errors')}</h3>
                <span className='text-muted-foreground text-xs'>
                  {t('Error events')} / {t('Requests')}
                </span>
              </div>
              {data.top_errors.map((row) => {
                const code = row.error_code || t('No error code')
                const label = `HTTP ${row.status_code} · ${code}`
                return (
                  <Button
                    key={label}
                    size='sm'
                    variant='ghost'
                    className='aria-pressed:bg-muted h-8 w-full justify-start gap-2 px-2'
                    title={row.sample || label}
                    {...focusProps(label, {
                      status_code: String(row.status_code),
                      error_code: row.error_code || '<nil>',
                    })}
                  >
                    <StatusBadge
                      variant={statusTone(row.status_code)}
                      size='sm'
                      label={String(row.status_code)}
                      copyable={false}
                    />
                    <span className='min-w-0 flex-1 truncate text-left'>
                      {code}
                      {row.sample && (
                        <span className='text-muted-foreground ms-2 font-normal'>
                          {row.sample}
                        </span>
                      )}
                    </span>
                    <span className='tabular-nums'>
                      {formatNumber(row.total, locale)}{' '}
                      <span className='text-muted-foreground'>
                        / {formatNumber(row.requests, locale)}
                      </span>
                    </span>
                  </Button>
                )
              })}
            </div>
            <Tabs defaultValue='channels' className='min-w-0 gap-1 px-2 py-3'>
              <TabsList className='mx-2 h-7' aria-label={t('Error events')}>
                {rankings.map((ranking) => (
                  <TabsTrigger
                    key={ranking.id}
                    value={ranking.id}
                    className='text-xs'
                  >
                    {ranking.title}
                  </TabsTrigger>
                ))}
              </TabsList>
              {rankings.map((ranking) => (
                <TabsContent key={ranking.id} value={ranking.id}>
                  {ranking.rows.length === 0 && (
                    <p className='text-muted-foreground p-2 text-xs'>
                      {t('No data')}
                    </p>
                  )}
                  {ranking.rows.map((row) => (
                    <Button
                      key={row.label}
                      variant='ghost'
                      size='sm'
                      title={row.label}
                      className='aria-pressed:bg-muted h-8 w-full justify-start gap-2 px-2'
                      {...focusProps(
                        `${ranking.title} · ${row.label}`,
                        row.filters
                      )}
                    >
                      <span className='min-w-0 flex-1 truncate text-left'>
                        {row.label}
                      </span>
                      <Progress
                        aria-hidden
                        className='w-1/4'
                        value={(row.total / data.total) * 100}
                      />
                      <span className='min-w-8 text-right tabular-nums'>
                        {formatNumber(row.total, locale)}
                      </span>
                    </Button>
                  ))}
                </TabsContent>
              ))}
            </Tabs>
          </div>
          <p className='text-muted-foreground border-t px-3 py-1.5 text-xs'>
            {t(
              'Counts include failed attempts even if a retry succeeded. Select a peak or a ranked item to filter the list.'
            )}
          </p>
        </CollapsibleContent>
      )}
    </Collapsible>
  )
}
