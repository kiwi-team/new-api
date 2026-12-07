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
import { getRouteApi } from '@tanstack/react-router'
import { Plug, Plus, RefreshCw, Trash2 } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { StaticDataTable } from '@/components/data-table'
import { SectionPageLayout } from '@/components/layout'
import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { getModelPricing } from '@/features/model-pricing/api'
import { PriceDeliveryResults } from '@/features/model-pricing/price-delivery-results'
import { usePricePublisher } from '@/features/model-pricing/price-publication'
import { api } from '@/lib/api'
import { formatTimestampToDate } from '@/lib/format'
import {
  createServerError,
  getServerErrorMessage,
} from '@/lib/server-error-message'

import {
  deleteSyncEnvironment,
  getSyncEnvironments,
  testSyncEnvironment,
} from './api'
import { PriceCredentialsDialog } from './components/price-credentials-dialog'
import { SyncEnvironmentMutateDialog } from './components/sync-environment-mutate-dialog'
import { SyncLogsTab } from './components/sync-logs-tab'
import { SYNC_ENVIRONMENT_STATUS, type SyncEnvironment } from './types'

const route = getRouteApi('/_authenticated/sync-environments/')

export function SyncEnvironmentsPage() {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const search = route.useSearch()
  const navigate = route.useNavigate()
  const activeTab = search.tab ?? 'environments'
  const [mutateState, setMutateState] = useState<{
    currentRow?: SyncEnvironment
  } | null>(null)
  const [deleteTarget, setDeleteTarget] = useState<SyncEnvironment | null>(null)
  const [credentials, setCredentials] = useState<
    SyncEnvironment | 'incoming' | null
  >(null)
  const [testingId, setTestingId] = useState<number | null>(null)

  const environmentsQuery = useQuery({
    queryKey: ['sync-environments', 'list'],
    queryFn: getSyncEnvironments,
  })

  const refresh = () =>
    queryClient.invalidateQueries({ queryKey: ['sync-environments'] })

  const handleTest = async (environment: SyncEnvironment) => {
    setTestingId(environment.id)
    try {
      const res = await testSyncEnvironment(environment.id)
      if (!res.success) {
        toast.error(getServerErrorMessage(res, t('Connection test failed')))
        return
      }
      if (res.data?.pricing_issue) {
        toast.warning(t('Connection test succeeded'), {
          description: t(res.data.pricing_issue),
        })
      } else {
        toast.success(t('Connection test succeeded'))
      }
    } finally {
      setTestingId(null)
    }
  }

  const handleDelete = async (environment: SyncEnvironment) => {
    setDeleteTarget(null)
    const res = await deleteSyncEnvironment(environment.id)
    if (!res.success) {
      toast.error(res.message || t('Operation failed'))
      return
    }
    toast.success(t('Deleted successfully'))
    await refresh()
  }

  return (
    <>
      <SectionPageLayout fixedContent>
        <SectionPageLayout.Title>{t('Environments')}</SectionPageLayout.Title>
        <SectionPageLayout.Actions>
          <div className='flex items-center gap-2'>
            <Button
              variant='outline'
              size='sm'
              onClick={() => void refresh()}
              disabled={environmentsQuery.isFetching}
            >
              <RefreshCw className='h-4 w-4' />
              {t('Refresh')}
            </Button>
            <Button
              size='sm'
              variant='outline'
              onClick={() => setCredentials('incoming')}
            >
              {t('Incoming price authorizations')}
            </Button>
            <Button size='sm' onClick={() => setMutateState({})}>
              <Plus className='h-4 w-4' />
              {t('Add environment')}
            </Button>
          </div>
        </SectionPageLayout.Actions>
        <SectionPageLayout.Content>
          <div className='flex h-full min-h-0 flex-col gap-4'>
            <Tabs
              value={activeTab}
              onValueChange={(tab) =>
                void navigate({
                  search: { tab: tab as 'environments' | 'logs' },
                })
              }
            >
              <TabsList>
                <TabsTrigger value='environments'>
                  {t('Environments')}
                </TabsTrigger>
                <TabsTrigger value='logs'>{t('Sync history')}</TabsTrigger>
              </TabsList>
            </Tabs>

            <div className='min-h-0 flex-1 overflow-auto'>
              {activeTab === 'logs' ? (
                <>
                  <PricePublicationHistory />
                  <SyncLogsTab />
                </>
              ) : (
                <StaticDataTable
                  tableClassName='min-w-max'
                  data={environmentsQuery.data ?? []}
                  getRowKey={(environment) => environment.id}
                  emptyContent={t('No environments configured')}
                  emptyClassName='text-muted-foreground py-8'
                  columns={[
                    {
                      id: 'id',
                      header: t('ID'),
                      cell: (environment) => environment.id,
                    },
                    {
                      id: 'name',
                      header: t('Environment name'),
                      cellClassName: 'font-medium',
                      cell: (environment) => environment.name,
                    },
                    {
                      id: 'url',
                      header: t('API URL'),
                      cell: (environment) => environment.api_url,
                    },
                    {
                      id: 'user',
                      header: t('New-API user ID'),
                      cell: (environment) => environment.new_api_user || '-',
                    },
                    {
                      id: 'status',
                      header: t('Status'),
                      cell: (environment) => (
                        <StatusBadge
                          label={
                            environment.status ===
                            SYNC_ENVIRONMENT_STATUS.ENABLED
                              ? t('Enabled')
                              : t('Disabled')
                          }
                          variant={
                            environment.status ===
                            SYNC_ENVIRONMENT_STATUS.ENABLED
                              ? 'success'
                              : 'neutral'
                          }
                          size='sm'
                          copyable={false}
                        />
                      ),
                    },
                    {
                      id: 'remark',
                      header: t('Remark'),
                      cell: (environment) => environment.remark || '-',
                    },
                    {
                      id: 'created',
                      header: t('Created at'),
                      cell: (environment) =>
                        environment.created_time
                          ? formatTimestampToDate(environment.created_time)
                          : '-',
                    },
                    {
                      id: 'actions',
                      header: t('Actions'),
                      cell: (environment) => (
                        <div className='flex gap-1'>
                          <Button
                            variant='outline'
                            size='sm'
                            onClick={() => setCredentials(environment)}
                          >
                            {t('Price sync token')}
                          </Button>
                          <Button
                            variant='outline'
                            size='sm'
                            disabled={testingId === environment.id}
                            onClick={() => void handleTest(environment)}
                          >
                            <Plug className='h-4 w-4' />
                            {t('Test connection')}
                          </Button>
                          <Button
                            variant='outline'
                            size='sm'
                            onClick={() =>
                              setMutateState({ currentRow: environment })
                            }
                          >
                            {t('Edit')}
                          </Button>
                          <Button
                            variant='ghost'
                            size='icon'
                            className='text-destructive'
                            aria-label={t('Delete')}
                            onClick={() => setDeleteTarget(environment)}
                          >
                            <Trash2 className='h-4 w-4' />
                          </Button>
                        </div>
                      ),
                    },
                  ]}
                />
              )}
            </div>
          </div>
        </SectionPageLayout.Content>
      </SectionPageLayout>

      {credentials !== null && (
        <PriceCredentialsDialog
          environment={credentials === 'incoming' ? undefined : credentials}
          onClose={() => setCredentials(null)}
        />
      )}

      {mutateState !== null && (
        <SyncEnvironmentMutateDialog
          open
          onOpenChange={(open) => !open && setMutateState(null)}
          currentRow={mutateState.currentRow}
          onSaved={() => void refresh()}
        />
      )}

      <ConfirmDialog
        open={deleteTarget !== null}
        onOpenChange={(open) => !open && setDeleteTarget(null)}
        title={t('Delete environment')}
        desc={`${t('Confirm deletion')}: ${deleteTarget?.name ?? ''}`}
        destructive
        handleConfirm={() => {
          if (deleteTarget) void handleDelete(deleteTarget)
        }}
      />
    </>
  )
}

function PricePublicationHistory() {
  const { t } = useTranslation()
  const publisher = usePricePublisher()
  const [name, setName] = useState('')
  const send = useMutation({
    mutationFn: async () => {
      const model = name.trim()
      const snapshot = await getModelPricing([model])
      const changes = [
        { model_name: model, expected_version: snapshot.entries[0].version },
      ]
      const opts = await publisher.choose({
        models: [model],
        intent: JSON.stringify(changes),
        confirm: true,
        deleting: false,
        remoteOnly: true,
      })
      if (!opts) return
      const { data } = await api.post('/api/sync/price-publications', {
        changes,
        publish: opts,
      })
      if (!data.success) throw createServerError(data, 'Operation failed')
      publisher.completed(data.data.publication_id)
    },
  })
  return (
    <section className='space-y-3'>
      <div className='flex gap-2'>
        <Input
          aria-label={t('Model name')}
          placeholder={t('Model name')}
          value={name}
          onChange={(e) => setName(e.target.value)}
        />
        <Button
          variant='outline'
          disabled={!name.trim() || send.isPending}
          onClick={() => send.mutate()}
        >
          {t('Publish saved price')}
        </Button>
      </div>
      {send.isError && <p role='alert'>{send.error.message}</p>}
      <PriceDeliveryResults />
      {publisher.dialog}
    </section>
  )
}
