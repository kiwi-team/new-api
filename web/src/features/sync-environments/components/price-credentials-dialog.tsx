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
import { toast } from 'sonner'

import { CopyButton } from '@/components/copy-button'
import { Dialog } from '@/components/dialog'
import { ErrorState } from '@/components/error-state'
import { JsonCodeEditor } from '@/components/json-code-editor'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'
import {
  SecureVerificationDialog,
  useSecureVerification,
} from '@/features/auth/secure-verification'
import { api } from '@/lib/api'
import {
  createServerError,
  getServerErrorMessage,
} from '@/lib/server-error-message'

import type { SyncEnvironment } from '../types'

type PriceRegistration = {
  source_site_id: string
  token_sha256: string
  allowed_ips: string[]
  scope: string
}

type CredentialView = {
  version: string
  registrations?: PriceRegistration[]
  registration?: PriceRegistration
  configured?: boolean
  error?: string
}

export function PriceCredentialsDialog({
  environment,
  onClose,
}: {
  environment?: SyncEnvironment
  onClose: () => void
}) {
  const { t } = useTranslation()
  const client = useQueryClient()
  const id = environment?.id ?? 0
  const path = environment
    ? `/api/sync/environments/${id}/price-token`
    : '/api/sync/price-authorizations'
  const queryKey = ['price-credentials', id]
  const query = useQuery({
    queryKey,
    gcTime: 0,
    staleTime: Infinity,
    queryFn: async ({ signal }): Promise<CredentialView> => {
      const { data } = await api.get(path, { signal })
      if (!data.success) throw createServerError(data)
      return data.data
    },
  })
  const verification = useSecureVerification()
  const [draft, setDraft] = useState<string | null>(null)
  const contents =
    draft ?? JSON.stringify(query.data?.registrations ?? [], null, 2)
  const change = useMutation({
    mutationFn: async () => {
      const view = query.data
      if (!view) return
      let hash = view.version
      if (!environment) {
        let list: unknown
        try {
          list = JSON.parse(contents)
        } catch {
          /* Show the same localized message for invalid JSON and non-array input. */
        }
        if (!Array.isArray(list)) {
          throw new Error(
            t('Enter a JSON array of incoming price authorizations')
          )
        }
        const { md } = await import('node-forge')
        hash = md.sha256
          .create()
          .update(`${view.version}\n${contents}`, 'utf8')
          .digest()
          .toHex()
      }
      const proof = await verification.requestVerification({
        scope: 'pricing.credential.manage',
        context: { environment_id: id, change_hash: hash },
      })
      if (!proof) return
      const config = { headers: { 'X-Security-Proof': proof.proof_token } }
      const response = environment
        ? await api.post(path, { version: view.version }, config)
        : await api.put(path, { version: view.version, contents }, config)
      if (!response.data.success) throw createServerError(response.data)
      client.setQueryData(queryKey, response.data.data as CredentialView)
      setDraft(null)
      toast.success(t('Saved successfully'))
    },
    meta: { errorToast: false },
  })
  const view = query.data
  const phase = verification.dialogProps.state.phase
  const title = environment
    ? t('Price sync token')
    : t('Incoming price authorizations')
  return (
    <>
      <Dialog
        open={phase === 'idle' || phase === 'loading'}
        onOpenChange={(open) => {
          if (!open && !change.isPending) onClose()
        }}
        title={title}
        description={
          environment
            ? `${environment.name} · ${environment.api_url}`
            : 'PRICING_SYNC_TOKENS'
        }
      >
        {query.isPending && <LoadingState />}
        {query.isError && (
          <ErrorState
            description={getServerErrorMessage(query.error)}
            onRetry={() => void query.refetch()}
          />
        )}
        {view && (
          <div className='space-y-4'>
            {environment ? (
              <>
                <p>
                  {t(
                    'Copy the registration to the receiving site and add the sending server’s outbound IP addresses.'
                  )}
                </p>
                {view.registration && (
                  <CopyButton
                    aria-label={t('Copy receiver configuration')}
                    value={JSON.stringify([view.registration], null, 2)}
                    size='sm'
                    variant='outline'
                  >
                    {t('Copy receiver configuration')}
                  </CopyButton>
                )}
                {view.configured && (
                  <p>
                    {t(
                      'Replacing this token requires updating the authorization on the receiving site.'
                    )}
                  </p>
                )}
              </>
            ) : (
              <>
                <p>
                  {t(
                    'Paste registrations as a JSON array. Fill allowed_ips with exact outbound IP addresses. Keep existing entries to retain their access, or save [] to revoke all.'
                  )}
                </p>
                <JsonCodeEditor
                  value={contents}
                  onChange={setDraft}
                  ariaLabel={title}
                />
              </>
            )}
            {view.error && <p role='alert'>{t(view.error)}</p>}
            {change.isError && (
              <p className='text-destructive' role='alert'>
                {getServerErrorMessage(change.error)}
              </p>
            )}
            <div className='flex justify-end gap-2'>
              <Button
                variant='outline'
                disabled={change.isPending}
                onClick={onClose}
              >
                {t('Close')}
              </Button>
              <Button
                disabled={
                  change.isPending ||
                  (!environment && draft === null && !view.error)
                }
                onClick={() => change.mutate()}
              >
                {environment &&
                  !view.configured &&
                  t('Generate price sync token')}
                {environment &&
                  view.configured &&
                  t('Replace price sync token')}
                {!environment && t('Save')}
              </Button>
            </div>
          </div>
        )}
      </Dialog>
      <SecureVerificationDialog {...verification.dialogProps} />
    </>
  )
}
