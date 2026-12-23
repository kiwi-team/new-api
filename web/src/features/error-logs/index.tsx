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
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { getRouteApi } from '@tanstack/react-router'
import { ChevronDown, Download, Search, X } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { StaticDataTable } from '@/components/data-table'
import { SectionPageLayout } from '@/components/layout'
import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from '@/components/ui/collapsible'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Pagination,
  PaginationContent,
  PaginationItem,
} from '@/components/ui/pagination'
import {
  getLogChannelOptions,
  getLogClientUidOptions,
  getLogTokenIdOptions,
} from '@/features/usage-logs/api'
import { CompactDateTimeRangePicker } from '@/features/usage-logs/components/compact-date-time-range-picker'
import { LogFilterCombobox } from '@/features/usage-logs/components/log-filter-combobox'
import { useDebounce } from '@/hooks/use-debounce'
import { toIntlLocale } from '@/i18n/languages'
import {
  formatNumber,
  formatRequestBodySize,
  formatTimestampToDate,
} from '@/lib/format'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { exportErrorLogsCsv, getErrorLogs } from './api'
import { ErrorLogDetailSheet } from './components/error-log-detail-sheet'
import { ErrorLogOverview } from './components/error-log-overview'
import {
  EXPORT_MAX_RANGE_HOURS,
  errorLogRowKey,
  formatUseTime,
  isRangeExportable,
  statusTone,
} from './lib'
import type { ErrorLog, ErrorLogFilters, ErrorLogFocus } from './types'

const route = getRouteApi('/_authenticated/error-logs/')
const PAGE_SIZE = 20

export function ErrorLogsPage() {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const queryClient = useQueryClient()
  const search = route.useSearch()
  const navigate = route.useNavigate()
  const isRoot = useAuthStore(
    (state) => state.auth.user?.role === ROLE.SUPER_ADMIN
  )

  const page = search.page ?? 1
  const [timeRange, setTimeRange] = useState<{ start?: Date; end?: Date }>(
    () => {
      const now = Date.now()
      return {
        start: new Date(now - 3_600_000),
        end: new Date(now + 3_600_000),
      }
    }
  )
  const [modelName, setModelName] = useState('')
  const [requestId, setRequestId] = useState('')
  const [messageId, setMessageId] = useState('')
  const [upstreamRequestId, setUpstreamRequestId] = useState('')
  const [upstreamMessageId, setUpstreamMessageId] = useState('')
  const [statusCode, setStatusCode] = useState('')
  const [errorCode, setErrorCode] = useState('')
  const [logId, setLogId] = useState('')
  const [ip, setIp] = useState('')
  const [channelId, setChannelId] = useState('')
  const [tokenId, setTokenId] = useState('')
  const [clientUserId, setClientUserId] = useState('')
  const [mtSessionId, setMtSessionId] = useState('')
  const [traceId, setTraceId] = useState('')
  const [trajId, setTrajId] = useState('')
  const [sessionId, setSessionId] = useState('')
  const [selected, setSelected] = useState<ErrorLog | null>(null)
  const clientUidKeyword = useDebounce(clientUserId.trim(), 300)
  const moreFilterCount = [
    statusCode,
    errorCode,
    logId,
    ip,
    messageId,
    upstreamRequestId,
    upstreamMessageId,
    mtSessionId,
    traceId,
    trajId,
    sessionId,
  ].filter((value) => value.trim()).length

  // Filters apply on submit so typing an id does not fire a query per key.
  const [filters, setFilters] = useState<ErrorLogFilters>(() => ({
    start_timestamp: timeRange.start
      ? Math.floor(timeRange.start.getTime() / 1000)
      : undefined,
    end_timestamp: timeRange.end
      ? Math.floor(timeRange.end.getTime() / 1000)
      : undefined,
  }))

  // A drill-down narrows the list only, leaving the overview available
  // for comparison and one-click switching between groups.
  const [focus, setFocus] = useState<ErrorLogFocus>()
  const listFilters = focus ? { ...filters, ...focus.filters } : filters
  const handleFocus = (next?: ErrorLogFocus) => {
    setFocus(next)
    void navigate({ search: { page: 1 } })
  }

  const logsQuery = useQuery({
    queryKey: ['error-logs', 'list', page, listFilters],
    queryFn: async () => {
      const result = await getErrorLogs({
        ...listFilters,
        p: page,
        page_size: PAGE_SIZE,
      })
      if (!result.success) {
        toast.error(result.message || t('Failed to load'))
        return { items: [], total: 0 }
      }
      return {
        items: result.data?.items ?? [],
        total: result.data?.total ?? 0,
      }
    },
  })
  const { data: channelOptions = [] } = useQuery({
    queryKey: ['error-logs', 'filter-options', 'channels'],
    queryFn: getLogChannelOptions,
    staleTime: 5 * 60 * 1000,
  })
  const { data: tokenOptions = [] } = useQuery({
    queryKey: ['error-logs', 'filter-options', 'token-ids'],
    queryFn: getLogTokenIdOptions,
    staleTime: 5 * 60 * 1000,
  })
  const { data: clientUidOptions = [] } = useQuery({
    queryKey: ['error-logs', 'filter-options', 'client-uids', clientUidKeyword],
    queryFn: () => getLogClientUidOptions(clientUidKeyword),
    placeholderData: (previousData) => previousData,
  })

  const buildFilters = (): ErrorLogFilters => ({
    start_timestamp: timeRange.start
      ? Math.floor(timeRange.start.getTime() / 1000)
      : undefined,
    end_timestamp: timeRange.end
      ? Math.floor(timeRange.end.getTime() / 1000)
      : undefined,
    status_code: statusCode,
    error_code: errorCode.trim(),
    model_name: modelName.trim(),
    request_id: requestId.trim(),
    message_id: messageId.trim(),
    ...(isRoot && {
      upstream_request_id: upstreamRequestId.trim(),
      upstream_message_id: upstreamMessageId.trim(),
    }),
    id: logId.trim(),
    ip: ip.trim(),
    channel: Number.parseInt(channelId, 10) || undefined,
    token_id: Number.parseInt(tokenId, 10) || undefined,
    client_user_id: clientUserId.trim(),
    // Correlation ids live inside the `extra` JSON blob; the backend trims
    // them server-side too, since they are usually pasted from other tools.
    mt_session_id: mtSessionId.trim(),
    trace_id: traceId.trim(),
    traj_id: trajId.trim(),
    session_id: sessionId.trim(),
  })

  const handleSearch = () => {
    const nextFilters = buildFilters()
    // Refresh the submitted first page even if these filters are cached.
    void queryClient.invalidateQueries({
      queryKey: ['error-logs', 'list', 1, nextFilters],
      exact: true,
      refetchType: 'all',
    })
    void queryClient.invalidateQueries({
      queryKey: ['error-logs', 'summary', nextFilters],
      exact: true,
    })
    setFilters(nextFilters)
    handleFocus()
  }

  const handleExport = async () => {
    const target = focus ? listFilters : buildFilters()
    if (!isRangeExportable(target.start_timestamp, target.end_timestamp)) {
      toast.warning(
        t('Export is limited to a {{hours}} hour range', {
          hours: EXPORT_MAX_RANGE_HOURS,
        })
      )
      return
    }
    try {
      const blob = await exportErrorLogsCsv(target)
      const url = window.URL.createObjectURL(blob)
      const link = document.createElement('a')
      link.href = url
      link.download = 'error_logs.csv'
      link.click()
      window.URL.revokeObjectURL(url)
    } catch {
      toast.error(t('Export failed'))
    }
  }

  const total = logsQuery.data?.total ?? 0
  const pageCount = Math.max(1, Math.ceil(total / PAGE_SIZE))

  return (
    <>
      <SectionPageLayout fixedContent>
        <SectionPageLayout.Title>{t('Error Logs')}</SectionPageLayout.Title>
        <SectionPageLayout.Actions>
          {isRoot && (
            <Button
              variant='outline'
              size='sm'
              onClick={() => void handleExport()}
            >
              <Download className='h-4 w-4' />
              {t('Export CSV')}
            </Button>
          )}
        </SectionPageLayout.Actions>
        <SectionPageLayout.Content>
          <div className='flex h-full min-h-0 flex-col gap-3 overflow-y-auto'>
            <Collapsible className='shrink-0'>
              <div className='grid grid-cols-2 items-end gap-2 sm:grid-cols-3 lg:flex lg:flex-wrap'>
                <div className='col-span-2 min-w-0 lg:w-[20rem]'>
                  <CompactDateTimeRangePicker
                    className='sm:text-xs'
                    start={timeRange.start}
                    end={timeRange.end}
                    onChange={setTimeRange}
                  />
                </div>
                <div className='grid min-w-0 gap-1.5 lg:min-w-24 lg:flex-1'>
                  <Label htmlFor='el-model'>{t('Model name')}</Label>
                  <Input
                    id='el-model'
                    value={modelName}
                    onChange={(event) => setModelName(event.target.value)}
                  />
                </div>
                <div className='grid min-w-0 gap-1.5 lg:min-w-24 lg:flex-1'>
                  <Label htmlFor='el-request'>{t('Request ID')}</Label>
                  <Input
                    id='el-request'
                    value={requestId}
                    onChange={(event) => setRequestId(event.target.value)}
                  />
                </div>
                <div className='grid min-w-0 gap-1.5 lg:min-w-24 lg:flex-1'>
                  <Label htmlFor='el-channel'>{t('Channel ID')}</Label>
                  <LogFilterCombobox
                    id='el-channel'
                    placeholder={t('Channel ID')}
                    options={channelOptions}
                    value={channelId}
                    onValueChange={setChannelId}
                  />
                </div>
                <div className='grid min-w-0 gap-1.5 lg:min-w-24 lg:flex-1'>
                  <Label htmlFor='el-token'>{t('Key ID')}</Label>
                  <LogFilterCombobox
                    id='el-token'
                    placeholder={t('Key ID')}
                    options={tokenOptions}
                    value={tokenId}
                    onValueChange={setTokenId}
                  />
                </div>
                <div className='grid min-w-0 gap-1.5 lg:min-w-24 lg:flex-1'>
                  <Label htmlFor='el-uid'>{t('Client UID')}</Label>
                  <LogFilterCombobox
                    id='el-uid'
                    placeholder={t('Client UID')}
                    options={clientUidOptions}
                    value={clientUserId}
                    onValueChange={setClientUserId}
                  />
                </div>
                <div className='flex flex-wrap items-center gap-1'>
                  <CollapsibleTrigger
                    render={
                      <Button
                        variant='outline'
                        size='sm'
                        className='group mb-0.5'
                      />
                    }
                  >
                    {t('More filters')}
                    {moreFilterCount > 0 && (
                      <span>({formatNumber(moreFilterCount, locale)})</span>
                    )}
                    <ChevronDown
                      aria-hidden
                      className='transition-transform group-aria-expanded:rotate-180'
                    />
                  </CollapsibleTrigger>
                  <Button
                    className='mb-0.5'
                    size='sm'
                    onClick={handleSearch}
                    disabled={logsQuery.isFetching}
                  >
                    <Search className='h-4 w-4' />
                    {t('Query')}
                  </Button>
                </div>
              </div>
              <CollapsibleContent>
                <div className='grid grid-cols-2 items-end gap-3 pt-3 sm:grid-cols-3 xl:grid-cols-5'>
                  <div className='grid gap-1.5'>
                    <Label htmlFor='el-status'>{t('Status code')}</Label>
                    <Input
                      id='el-status'
                      inputMode='numeric'
                      value={statusCode}
                      onChange={(event) => {
                        const value = event.target.value.trim()
                        if (/^\d{0,3}$/.test(value)) setStatusCode(value)
                      }}
                    />
                  </div>
                  <div className='grid gap-1.5'>
                    <Label htmlFor='el-code'>{t('Error code')}</Label>
                    <Input
                      id='el-code'
                      value={errorCode}
                      onChange={(event) => setErrorCode(event.target.value)}
                    />
                  </div>
                  <div className='grid gap-1.5'>
                    <Label htmlFor='el-id'>{t('ID')}</Label>
                    <Input
                      id='el-id'
                      inputMode='numeric'
                      value={logId}
                      onChange={(event) => setLogId(event.target.value)}
                    />
                  </div>
                  <div className='grid gap-1.5'>
                    <Label htmlFor='el-ip'>{t('IP Address')}</Label>
                    <Input
                      id='el-ip'
                      value={ip}
                      onChange={(event) => setIp(event.target.value)}
                    />
                  </div>
                  <div className='grid gap-1.5'>
                    <Label htmlFor='el-message'>{t('Message ID')}</Label>
                    <Input
                      id='el-message'
                      value={messageId}
                      onChange={(event) => setMessageId(event.target.value)}
                    />
                  </div>
                  {isRoot && (
                    <>
                      <div className='grid gap-1.5'>
                        <Label htmlFor='el-upstream-request'>
                          {t('Upstream Request ID')}
                        </Label>
                        <Input
                          id='el-upstream-request'
                          value={upstreamRequestId}
                          onChange={(event) =>
                            setUpstreamRequestId(event.target.value)
                          }
                        />
                      </div>
                      <div className='grid gap-1.5'>
                        <Label htmlFor='el-upstream-message'>
                          {t('Upstream Message ID')}
                        </Label>
                        <Input
                          id='el-upstream-message'
                          value={upstreamMessageId}
                          onChange={(event) =>
                            setUpstreamMessageId(event.target.value)
                          }
                        />
                      </div>
                    </>
                  )}
                  <div className='grid gap-1.5'>
                    <Label htmlFor='el-mt-session'>{t('MT Session ID')}</Label>
                    <Input
                      id='el-mt-session'
                      value={mtSessionId}
                      onChange={(event) => setMtSessionId(event.target.value)}
                    />
                  </div>
                  <div className='grid gap-1.5'>
                    <Label htmlFor='el-trace'>{t('Trace ID')}</Label>
                    <Input
                      id='el-trace'
                      value={traceId}
                      onChange={(event) => setTraceId(event.target.value)}
                    />
                  </div>
                  <div className='grid gap-1.5'>
                    <Label htmlFor='el-traj'>{t('Traj ID')}</Label>
                    <Input
                      id='el-traj'
                      value={trajId}
                      onChange={(event) => setTrajId(event.target.value)}
                    />
                  </div>
                  <div className='grid gap-1.5'>
                    <Label htmlFor='el-session'>{t('Session ID')}</Label>
                    <Input
                      id='el-session'
                      value={sessionId}
                      onChange={(event) => setSessionId(event.target.value)}
                    />
                  </div>
                </div>
              </CollapsibleContent>
            </Collapsible>

            {isRoot && (
              <div className='min-w-0 shrink-0'>
                <ErrorLogOverview
                  filters={filters}
                  focus={focus}
                  onFocus={handleFocus}
                />
              </div>
            )}
            {focus && (
              <div className='flex shrink-0 items-center gap-2 text-xs'>
                <span className='text-muted-foreground'>
                  {t('List filter')}
                </span>
                <Button
                  variant='secondary'
                  size='xs'
                  className='min-w-0'
                  aria-label={t('Clear filters')}
                  onClick={() => handleFocus()}
                >
                  <span className='truncate'>{focus.label}</span>
                  <X aria-hidden />
                </Button>
              </div>
            )}
            <div className='min-h-72 min-w-0 flex-1 overflow-auto'>
              <StaticDataTable
                tableClassName='min-w-max'
                data={logsQuery.data?.items ?? []}
                getRowKey={errorLogRowKey}
                emptyContent={
                  logsQuery.isPending
                    ? t('Loading...')
                    : t('No error logs for this range')
                }
                emptyClassName='text-muted-foreground py-8'
                columns={[
                  { id: 'id', header: t('ID'), cell: (log) => log.id },
                  {
                    id: 'time',
                    header: t('Time'),
                    cell: (log) => formatTimestampToDate(log.created_at),
                  },
                  {
                    id: 'status',
                    header: t('Status code'),
                    cell: (log) =>
                      log.status_code ? (
                        <StatusBadge
                          label={String(log.status_code)}
                          variant={statusTone(log.status_code)}
                          size='sm'
                          copyable={false}
                        />
                      ) : (
                        '-'
                      ),
                  },
                  {
                    id: 'code',
                    header: t('Error code'),
                    cell: (log) => (
                      <span
                        className='block max-w-52 truncate font-mono text-xs'
                        title={log.code}
                      >
                        {log.code && log.code !== '<nil>' ? log.code : '-'}
                      </span>
                    ),
                  },
                  {
                    id: 'message',
                    header: t('Message'),
                    cell: (log) => (
                      <span
                        className='block max-w-xs truncate'
                        title={log.message}
                      >
                        {log.message || '-'}
                      </span>
                    ),
                  },
                  {
                    id: 'model',
                    header: t('Model name'),
                    cellClassName: 'font-medium',
                    cell: (log) => log.model_name || '-',
                  },
                  {
                    id: 'channel',
                    header: t('Channel'),
                    cell: (log) =>
                      log.channel_name
                        ? `${log.channel_name} (#${log.channel_id})`
                        : '-',
                  },
                  {
                    id: 'latency',
                    header: t('Latency'),
                    cell: (log) => formatUseTime(log.use_time_ms),
                  },
                  {
                    id: 'actions',
                    header: t('Actions'),
                    cell: (log) => (
                      <Button
                        variant='outline'
                        size='sm'
                        onClick={() => setSelected(log)}
                      >
                        {t('Details')}
                      </Button>
                    ),
                  },
                  {
                    id: 'request-path',
                    header: t('Request Path'),
                    cellClassName: 'font-mono text-xs',
                    cell: (log) => log.request_path || '-',
                  },
                  {
                    id: 'ip',
                    header: t('IP Address'),
                    cellClassName: 'font-mono text-xs',
                    cell: (log) => log.ip || '-',
                  },
                  {
                    id: 'token',
                    header: t('Key'),
                    cell: (log) => log.token_name || '-',
                  },
                  {
                    id: 'request-body-size',
                    header: t('Request body size'),
                    cell: (log) =>
                      formatRequestBodySize(log.request_body_size, locale),
                  },
                  {
                    id: 'client-uid',
                    header: t('Client UID'),
                    cell: (log) => log.client_user_id || '-',
                  },
                  {
                    id: 'request-id',
                    header: t('Request ID'),
                    cell: (log) =>
                      log.request_id ? (
                        <span className='block max-w-48 truncate font-mono text-xs'>
                          {log.request_id}
                        </span>
                      ) : (
                        '-'
                      ),
                  },
                ]}
              />
            </div>

            <div className='flex shrink-0 flex-wrap items-center justify-between gap-y-2'>
              <span className='text-muted-foreground text-sm'>
                {t('Total')}: {formatNumber(total, locale)}
              </span>
              <Pagination>
                <PaginationContent>
                  <PaginationItem>
                    <Button
                      variant='outline'
                      size='sm'
                      disabled={page <= 1}
                      onClick={() =>
                        void navigate({ search: { page: page - 1 } })
                      }
                    >
                      {t('Previous')}
                    </Button>
                  </PaginationItem>
                  <PaginationItem>
                    <span className='px-3 text-sm'>
                      {formatNumber(page, locale)} /{' '}
                      {formatNumber(pageCount, locale)}
                    </span>
                  </PaginationItem>
                  <PaginationItem>
                    <Button
                      variant='outline'
                      size='sm'
                      disabled={page >= pageCount}
                      onClick={() =>
                        void navigate({ search: { page: page + 1 } })
                      }
                    >
                      {t('Next')}
                    </Button>
                  </PaginationItem>
                </PaginationContent>
              </Pagination>
            </div>
          </div>
        </SectionPageLayout.Content>
      </SectionPageLayout>

      <ErrorLogDetailSheet
        log={selected}
        onOpenChange={(open) => !open && setSelected(null)}
        canViewHeader={isRoot}
      />
    </>
  )
}
