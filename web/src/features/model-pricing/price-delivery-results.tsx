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
import { useMutation, useQuery } from '@tanstack/react-query'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { Dialog } from '@/components/dialog'
import { Button } from '@/components/ui/button'
import { api } from '@/lib/api'
import { createServerError } from '@/lib/server-error-message'

type Delivery = {
  id: number
  publication_id: number
  environment_name: string
  model_name: string
  status: string
  message: string
  created_at: string
  operator_id: number
  payload: string
  current_price?: string
  conflict_hash?: string
  applied_revision?: string
  operation: string
}
const statusKeys: Record<string, string> = {
  pending: 'Pending',
  sending: 'In progress',
  retry: 'Retry pending',
  blocked: 'Failed',
  conflict: 'Price conflict',
  applied: 'Applied',
  superseded: 'Superseded',
  paused: 'Paused',
}

export function PriceDeliveryResults({
  publicationId,
}: {
  publicationId?: number
}) {
  const { t } = useTranslation()
  const [page, setPage] = useState(1)
  const [review, setReview] = useState<Delivery | null>(null)
  const query = useQuery({
    queryKey: ['price-publications', publicationId, page],
    queryFn: async (): Promise<Delivery[]> => {
      const { data } = await api.get(
        publicationId
          ? `/api/sync/price-publications/${publicationId}`
          : '/api/sync/price-publications',
        { params: { p: page, page_size: 25 } }
      )
      if (!data?.success) throw createServerError(data, 'Operation failed')
      return data.data
    },
    refetchInterval: (q) =>
      q.state.data?.some((row) =>
        ['pending', 'retry', 'sending', 'paused'].includes(row.status)
      )
        ? 3000
        : false,
  })
  const retry = useMutation({
    mutationFn: async (row: Delivery) => {
      const { data } = await api.post(
        `/api/sync/price-publications/${row.publication_id}/retry`,
        { delivery_id: row.id, confirmed_hash: row.conflict_hash || undefined }
      )
      if (!data?.success) throw createServerError(data, 'Operation failed')
    },
    onSuccess: () => {
      setReview(null)
      void query.refetch()
    },
  })
  const snapshot = review && JSON.parse(review.payload)
  return (
    <div className='space-y-3'>
      {query.isLoading && <p>{t('Loading...')}</p>}
      {query.isError && (
        <Button variant='outline' onClick={() => void query.refetch()}>
          {t('Retry')}
        </Button>
      )}
      {query.data?.map((row) => (
        <div
          key={row.id}
          className='flex flex-wrap items-center gap-2 rounded-md border p-2'
        >
          <span className='flex-1 break-all'>
            {row.environment_name} · {row.model_name}
            <small className='text-muted-foreground block'>
              {row.operation === 'delete'
                ? t('Delete price')
                : t('Save model prices')}{' '}
              · #{row.publication_id} · {t('Operator')} {row.operator_id} ·{' '}
              {new Date(row.created_at).toLocaleString()}
            </small>
          </span>
          <span>
            {t(statusKeys[row.status] ?? row.status)}
            {row.status === 'superseded' &&
              row.applied_revision &&
              ` · #${row.applied_revision}`}
          </span>
          {['retry', 'paused', 'blocked', 'conflict'].includes(row.status) && (
            <Button
              size='sm'
              variant='outline'
              disabled={retry.isPending}
              onClick={() =>
                row.status === 'conflict' ? setReview(row) : retry.mutate(row)
              }
            >
              {row.status === 'conflict' ? t('Review changes') : t('Retry')}
            </Button>
          )}
          {row.message && (
            <p className='text-muted-foreground w-full text-sm break-words'>
              {t(row.message)}
            </p>
          )}
        </div>
      ))}
      {!publicationId && (
        <div className='flex gap-2'>
          <Button
            variant='outline'
            disabled={page === 1}
            onClick={() => setPage(page - 1)}
          >
            {t('Previous')}
          </Button>
          <Button
            variant='outline'
            disabled={query.data?.length !== 25}
            onClick={() => setPage(page + 1)}
          >
            {t('Next')}
          </Button>
        </div>
      )}
      {retry.isError && <p role='alert'>{retry.error.message}</p>}
      {review && (
        <Dialog
          open
          onOpenChange={(o) => !o && setReview(null)}
          title={t('Review changes')}
          description={`${review.environment_name} · ${review.model_name}`}
          footer={
            <Button
              disabled={retry.isPending}
              onClick={() => retry.mutate(review)}
            >
              {t('Confirm and retry')}
            </Button>
          }
        >
          <p>{t('Current Price')}</p>
          <pre className='overflow-auto break-all whitespace-pre-wrap'>
            {review.current_price || '{}'}
          </pre>
          <p>{t('Price after saving')}</p>
          <pre className='overflow-auto break-all whitespace-pre-wrap'>
            {review.operation === 'delete'
              ? t('Delete price')
              : JSON.stringify(
                  {
                    base: snapshot.base,
                    plugin_expressions: snapshot.plugin_expressions,
                  },
                  null,
                  2
                )}
          </pre>
        </Dialog>
      )}
    </div>
  )
}
