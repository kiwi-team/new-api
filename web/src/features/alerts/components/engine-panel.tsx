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
import { useTranslation } from 'react-i18next'

import { StaticDataTable } from '@/components/data-table'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Badge } from '@/components/ui/badge'
import { toIntlLocale } from '@/i18n/languages'

import { alertRequest } from '../api'
import { alertLabel } from '../lib/labels'
import type { EngineHealth } from '../types'

export function EnginePanel() {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const query = useQuery({
    queryKey: ['alerts', 'engine-health'],
    queryFn: () => alertRequest<EngineHealth>('engine-health'),
    refetchInterval: 10000,
  })
  if (query.isPending) return <LoadingState />
  if (query.isError) return <ErrorState onRetry={() => void query.refetch()} />
  const health = query.data
  const date = (v: number) => (v ? new Date(v).toLocaleString(locale) : '—')
  return (
    <section className='space-y-4'>
      <Badge variant='outline'>
        {t(health.enabled ? 'Enabled' : 'Disabled')}
      </Badge>
      <p>
        {t('Revision')} · {health.revision}　{t('Dropped observations')} ·{' '}
        {health.dropped}
      </p>
      {health.reason && <p role='status'>{alertLabel(health.reason, t)}</p>}
      {!!health.uncovered_nodes?.length && (
        <p role='status'>
          {t('Uncovered nodes')} · {health.uncovered_nodes.join(', ')}
        </p>
      )}
      <StaticDataTable
        data={health.sources ?? []}
        getRowKey={(row) => row.boot_id || row.node_id}
        columns={[
          { id: 'node', header: t('Node'), cell: (row) => row.node_id },
          {
            id: 'mode',
            header: t('Mode'),
            cell: (row) => (
              <>
                {alertLabel(row.mode, t)}
                {row.reason && (
                  <p className='text-muted-foreground max-w-64 text-sm whitespace-normal'>
                    {alertLabel(row.reason, t)}
                  </p>
                )}
              </>
            ),
          },
          {
            id: 'revision',
            header: t('Revision'),
            cell: (row) => row.revision,
          },
          {
            id: 'confirmed',
            header: t('Last updated'),
            cell: (row) => date(row.confirmed_at),
          },
          {
            id: 'collected',
            header: t('Last collection'),
            cell: (row) => date(row.last_collected_at),
          },
        ]}
        emptyContent={t('No covered producers')}
      />
    </section>
  )
}
