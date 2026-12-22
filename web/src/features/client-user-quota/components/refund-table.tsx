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
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { StaticDataTable } from '@/components/data-table'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'

import { billingTime, refundHistory, refundUSD } from '../lib/refunds'

export function RefundTable({ uid }: { uid: string }) {
  const { t } = useTranslation()
  const [page, setPage] = useState(0)
  const history = useQuery({
    queryKey: ['uid-refunds', uid, page],
    queryFn: () => refundHistory(uid, page),
  })
  if (history.isPending) return <LoadingState />
  if (history.isError) {
    return <ErrorState onRetry={() => void history.refetch()} />
  }
  return (
    <>
      <StaticDataTable
        className='max-h-[52vh] overflow-auto'
        data={history.data}
        getRowKey={(row) => row.id}
        emptyContent={t('No data')}
        columns={[
          {
            id: 'time',
            header: t('Refund time (UTC+8)'),
            cell: (row) => billingTime(row.created_at),
          },
          {
            id: 'scope',
            header: t('Budget'),
            cell: (row) =>
              row.project_name
                ? `${row.project_name} #${row.plan_id}`
                : t('Non-project'),
          },
          {
            id: 'amount',
            header: t('Refund'),
            cell: (row) => (
              <div>
                {refundUSD(row.refund_quota)}
                {!row.logged_at && <div>{t('Log pending')}</div>}
              </div>
            ),
          },
          {
            id: 'operator',
            header: t('Recorded at (UTC+8)'),
            cell: (row) => (
              <div>
                {billingTime(row.operated_at || row.created_at)}
                <div className='text-muted-foreground text-xs'>
                  {t('Operator')} #{row.operator_id}
                </div>
              </div>
            ),
          },
          {
            id: 'reason',
            header: t('Reason'),
            cell: (row) => (
              <div className='max-w-56 min-w-32 wrap-anywhere whitespace-normal'>
                {row.reason}
                <div className='text-muted-foreground text-xs'>
                  {row.refund_no}
                </div>
              </div>
            ),
          },
        ]}
      />
      <div className='flex items-center justify-end gap-2'>
        <Button
          variant='outline'
          size='sm'
          disabled={page === 0 || history.isFetching}
          onClick={() => setPage(page - 1)}
        >
          {t('Previous')}
        </Button>
        <Button
          variant='outline'
          size='sm'
          disabled={history.data.length < 50 || history.isFetching}
          onClick={() => setPage(page + 1)}
        >
          {t('Next')}
        </Button>
      </div>
    </>
  )
}
