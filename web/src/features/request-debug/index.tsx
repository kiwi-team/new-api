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
import { useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { SectionPageLayout } from '@/components/layout'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'
import { Combobox } from '@/components/ui/combobox'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import { formatBytes, formatDateTimeStr } from '@/lib/format'
import { getServerErrorMessage } from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import {
  createPreview,
  listPreviewChannels,
  listPreviews,
  type PreviewRecord,
} from './api'
import { PreviewBody } from './preview-body'

export function RequestDebug() {
  const { t } = useTranslation()
  const userID = useAuthStore((state) => state.auth.user?.id)
  const queryClient = useQueryClient()
  const [channel, setChannel] = useState<string | null>(null)
  const draftInput = useRef<HTMLTextAreaElement>(null)
  const [hasDraft, setHasDraft] = useState(false)
  const fileInput = useRef<HTMLInputElement>(null)
  const [file, setFile] = useState<File | null>(null)
  const [selectedID, setSelectedID] = useState('')
  const channels = useQuery({
    queryKey: ['request-debug-channels', userID],
    queryFn: listPreviewChannels,
  })
  const historyKey = ['request-debug-history', userID]
  const history = useQuery({ queryKey: historyKey, queryFn: listPreviews })
  const create = useMutation({
    gcTime: 0,
    mutationFn: createPreview,
    onSuccess: (record) => {
      queryClient.setQueryData<PreviewRecord[]>(historyKey, (old) => [
        record,
        ...(old ?? []).filter((r) => r.id !== record.id),
      ])
      setSelectedID(record.id)
      void queryClient.invalidateQueries({ queryKey: historyKey })
    },
  })
  const records = history.data ?? []
  const active = records.find((r) => r.id === selectedID) ?? records[0]
  return (
    <SectionPageLayout>
      <SectionPageLayout.Title>{t('Request debugger')}</SectionPageLayout.Title>
      <SectionPageLayout.Content>
        <div className='grid items-start gap-6 xl:grid-cols-2'>
          <form
            className='space-y-4'
            onSubmit={(event) => {
              event.preventDefault()
              if (!channel || (!file && !hasDraft) || create.isPending) return
              create.mutate({
                channel,
                body:
                  file ??
                  new Blob([draftInput.current?.value ?? ''], {
                    type: 'application/json',
                  }),
              })
            }}
          >
            <p className='text-muted-foreground text-sm'>
              {t(
                'Preview an OpenAI Chat Completions request with the selected channel. This does not run the model.'
              )}
            </p>
            <div className='space-y-2'>
              <Label htmlFor='debug-channel'>{t('Channel')}</Label>
              <Combobox
                id='debug-channel'
                aria-label={t('Channel')}
                options={channels.data ?? []}
                value={channel}
                onValueChange={setChannel}
                placeholder={t('Select channel')}
              />
            </div>
            <div className='space-y-2'>
              <Label htmlFor='debug-draft'>{t('Request body')}</Label>
              <Textarea
                id='debug-draft'
                className='h-64 font-mono text-xs'
                spellCheck={false}
                ref={draftInput}
                onChange={(event) => setHasDraft(event.target.value.length > 0)}
                disabled={Boolean(file)}
                placeholder='{"model":"…","messages":[{"role":"user","content":"…"}]}'
              />
            </div>
            <div className='space-y-2'>
              <Label htmlFor='debug-file'>{t('Upload JSON file')}</Label>
              <Input
                ref={fileInput}
                id='debug-file'
                type='file'
                accept='.json,application/json'
                onChange={(event) => setFile(event.target.files?.[0] ?? null)}
              />
              {file && (
                <Button
                  type='button'
                  variant='outline'
                  size='sm'
                  onClick={() => {
                    setFile(null)
                    if (fileInput.current) fileInput.current.value = ''
                  }}
                >
                  {t('Clear')}
                </Button>
              )}
            </div>
            <Button
              type='submit'
              disabled={!channel || (!file && !hasDraft) || create.isPending}
            >
              {create.isPending && <LoadingState inline size='sm' />}
              {t('Preview request')}
            </Button>
            {(create.error || channels.error) && (
              <p className='text-destructive text-sm' role='alert'>
                {getServerErrorMessage(create.error ?? channels.error)}
              </p>
            )}
          </form>
          <section className='min-w-0 space-y-3'>
            <Label htmlFor='debug-history'>{t('Last 10 conversions')}</Label>
            {history.isPending && <LoadingState inline />}
            {history.isError && (
              <p role='alert'>{getServerErrorMessage(history.error)}</p>
            )}
            {history.isSuccess && active && (
              <>
                <Combobox
                  id='debug-history'
                  aria-label={t('Last 10 conversions')}
                  options={records.map((r) => ({
                    value: r.id,
                    label: `${formatDateTimeStr(new Date(r.created_at))} · ${r.channel_name} (#${r.channel_id}) · ${r.model}`,
                  }))}
                  value={active.id}
                  onValueChange={(id) => setSelectedID(id ?? '')}
                />
                <p className='text-muted-foreground text-sm break-all'>
                  <code>POST {active.path}</code> · {formatBytes(active.bytes)}
                </p>
                <PreviewBody key={active.id} id={active.id} />
              </>
            )}
            {history.isSuccess && !active && (
              <p className='text-muted-foreground text-sm'>
                {t('No previews yet')}
              </p>
            )}
          </section>
        </div>
      </SectionPageLayout.Content>
    </SectionPageLayout>
  )
}
