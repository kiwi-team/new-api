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
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { nanoid } from 'nanoid'
import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'

import { Dialog } from '@/components/dialog'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { api } from '@/lib/api'
import { handleServerError } from '@/lib/handle-server-error'
import { createServerError } from '@/lib/server-error-message'

import { getModelPricing } from './api'
import { PriceDeliveryResults } from './price-delivery-results'
import type { PricingValues } from './pricing'

export type PublicationOptions = {
  request_id: string
  environment_ids: number[]
}
type Target = { id: number; name: string; ready: boolean; reason?: string }
type Choice = {
  models: string[]
  includesDeletion?: boolean
  deleting: boolean
  confirm: boolean
  remoteOnly?: boolean
  details?: ReactNode
  intent: string
}
async function targets(): Promise<Target[]> {
  const { data } = await api.get('/api/sync/pricing-targets')
  if (!data?.success || !Array.isArray(data.data)) {
    throw createServerError(data, 'Failed to load environments')
  }
  return data.data
}

export function usePricePublisher() {
  const client = useQueryClient()
  const { t } = useTranslation()
  const [choice, setChoice] = useState<Choice | null>(null)
  const [envs, setEnvs] = useState<Target[]>([])
  const [selected, setSelected] = useState<number[]>([])
  const [loadFailed, setLoadFailed] = useState(false)
  const [loading, setLoading] = useState(false)
  const [publicationId, setPublicationId] = useState(0)
  const pending = useRef<((value: PublicationOptions | false) => void) | null>(
    null
  )
  const last = useRef({ intent: '', id: '' })
  const finish = useCallback((value: PublicationOptions | false) => {
    pending.current?.(value)
    pending.current = null
    setChoice(null)
  }, [])
  useEffect(
    () => () => {
      pending.current?.(false)
      pending.current = null
    },
    []
  )
  const confirm = useCallback(
    (intent: string, ids: number[]) => {
      const key = JSON.stringify([intent, [...ids].sort((a, b) => a - b)])
      if (last.current.intent !== key) {
        last.current = { intent: key, id: nanoid() }
      }
      finish({ request_id: last.current.id, environment_ids: ids })
    },
    [finish]
  )
  const load = useCallback(
    async (draft: Choice) => {
      const resolver = pending.current
      setLoading(true)
      setLoadFailed(false)
      try {
        const rows = await targets()
        if (resolver !== pending.current) return
        setEnvs(rows)
        setSelected(rows.filter((r) => r.ready).map((r) => r.id))
        if (!rows.length && !draft.confirm && !draft.deleting) {
          confirm(draft.intent, [])
        }
      } catch {
        if (resolver === pending.current) setLoadFailed(true)
      } finally {
        if (resolver === pending.current) setLoading(false)
      }
    },
    [confirm]
  )
  const choose = useCallback(
    (draft: Choice): Promise<PublicationOptions | false> => {
      if (pending.current) return Promise.resolve(false)
      setEnvs([])
      setSelected([])
      setChoice(draft)
      return new Promise((resolve) => {
        pending.current = resolve
        void load(draft)
      })
    },
    [load]
  )
  const completed = useCallback(
    (id?: number) => {
      last.current = { intent: '', id: '' }
      setPublicationId(id ?? 0)
      if (id) {
        void client.invalidateQueries({ queryKey: ['price-publications'] })
      }
    },
    [client]
  )
  const dialog = (
    <>
      {choice && (
        <Dialog
          open
          onOpenChange={(o) => !o && finish(false)}
          title={
            choice.deleting ? t('Delete price') : t('Confirm price changes')
          }
          description={choice.models.join(', ')}
          descriptionClassName='[overflow-wrap:anywhere]'
          footer={
            <>
              <Button variant='outline' onClick={() => finish(false)}>
                {t('Cancel')}
              </Button>
              {!choice.remoteOnly && (
                <Button
                  variant='outline'
                  onClick={() => confirm(choice.intent, [])}
                >
                  {choice.deleting ? t('Delete locally') : t('Save locally')}
                </Button>
              )}
              <Button
                variant={choice.deleting ? 'destructive' : 'default'}
                disabled={!selected.length || loading || loadFailed}
                onClick={() => confirm(choice.intent, selected)}
              >
                {choice.deleting
                  ? t('Delete and sync ({{count}})', { count: selected.length })
                  : t('Save and sync ({{count}})', { count: selected.length })}
              </Button>
            </>
          }
        >
          <div className='space-y-3'>
            {choice.details}
            {(choice.deleting || choice.includesDeletion) && (
              <p>{t('Built-in prices may apply after deletion.')}</p>
            )}
            {loading && <p>{t('Loading...')}</p>}
            {loadFailed && (
              <Button onClick={() => void load(choice)}>
                {t('Failed to load environments')} · {t('Retry')}
              </Button>
            )}
            {envs.map((env) => (
              <label key={env.id} className='flex items-center gap-2'>
                <Checkbox
                  checked={selected.includes(env.id)}
                  disabled={!env.ready}
                  onCheckedChange={(on) =>
                    setSelected((ids) =>
                      on ? [...ids, env.id] : ids.filter((id) => id !== env.id)
                    )
                  }
                />
                {env.name}
                {!env.ready &&
                  ` · ${t(env.reason || 'Generate a price sync token for this environment')}`}
              </label>
            ))}
          </div>
        </Dialog>
      )}
      {publicationId > 0 && (
        <Dialog
          open
          onOpenChange={(o) => !o && setPublicationId(0)}
          title={t('Saved locally')}
          description={t('Sync results')}
        >
          <PriceDeliveryResults publicationId={publicationId} />
        </Dialog>
      )}
    </>
  )
  return { choose, completed, dialog }
}

// Republishing reads only explicit overrides. Effective prices can come from
// built-ins or wildcard rules that belong to each site.
function hasSavedPricingExpression(configured: PricingValues): boolean {
  const expression = configured['billing_setting.billing_expr']
  if (
    configured['billing_setting.billing_mode'] === 'tiered_expr' &&
    typeof expression === 'string' &&
    expression.trim() !== ''
  ) {
    return true
  }
  const plugins = configured['billing_setting.plugin_billing_expr'] ?? {}
  return Object.values(plugins).some((value) => value.trim() !== '')
}

export function usePublishSavedPrices() {
  const { t } = useTranslation()
  const publisher = usePricePublisher()
  const publication = useMutation({
    mutationFn: async (names: string[]) => {
      const models = [...new Set(names)]
      if (!models.length) return
      const snapshot = await getModelPricing(models)
      const entries = new Map(
        snapshot.entries.map((entry) => [entry.model_name, entry])
      )
      const changes = []
      const skipped: string[] = []
      for (const name of models) {
        const entry = entries.get(name)
        if (!entry || !hasSavedPricingExpression(entry.configured)) {
          skipped.push(name)
          continue
        }
        changes.push({ model_name: name, expected_version: entry.version })
      }
      const guidance = t(
        'Save a model or plugin pricing expression before syncing. Built-in and legacy prices cannot be synced directly.'
      )
      if (!changes.length) throw new Error(guidance)
      const publishable = changes.map((change) => change.model_name)
      const options = await publisher.choose({
        models: publishable,
        details: skipped.length > 0 && (
          <Alert>
            <AlertTitle>{t('Models excluded from sync')}</AlertTitle>
            <AlertDescription className='[overflow-wrap:anywhere]'>
              <p>{skipped.join(', ')}</p>
              {guidance}
            </AlertDescription>
          </Alert>
        ),
        intent: JSON.stringify(changes),
        confirm: true,
        deleting: false,
        remoteOnly: true,
      })
      if (!options) return
      const { data } = await api.post('/api/sync/price-publications', {
        changes,
        publish: options,
      })
      if (!data.success) throw createServerError(data, 'Operation failed')
      const id = data.data.publication_id as number
      publisher.completed(id)
      return { id, models: publishable }
    },
    onError: (error) => handleServerError(error),
  })
  return { ...publication, dialog: publisher.dialog }
}
