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

import { CopyButton } from '@/components/copy-button'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { getServerErrorMessage } from '@/lib/server-error-message'

import { downloadPreview, readPreview } from './api'

export function PreviewBody(props: { id: string }) {
  const { t } = useTranslation()
  const [path, setPath] = useState('')
  const [pointer, setPointer] = useState('')
  const result = useQuery({
    queryKey: ['request-debug-body', props.id, pointer],
    queryFn: () => readPreview(props.id, pointer),
    retry: false,
    gcTime: 0,
  })
  const download = useMutation({ mutationFn: downloadPreview })
  return (
    <>
      <form
        className='space-y-2'
        onSubmit={(e) => {
          e.preventDefault()
          setPointer(path)
        }}
      >
        <Label htmlFor='debug-pointer'>{t('Field path (JSON Pointer)')}</Label>
        <div className='flex gap-2'>
          <Input
            id='debug-pointer'
            placeholder='/generationConfig/temperature'
            value={path}
            onChange={(event) => setPath(event.target.value)}
          />
          <Button type='submit' variant='outline'>
            {t('View')}
          </Button>
        </div>
      </form>
      {result.isPending && <LoadingState inline />}
      {result.isError && (
        <p role='alert' className='text-destructive text-sm'>
          {getServerErrorMessage(result.error)}
        </p>
      )}
      {result.isSuccess && (
        <>
          {result.data.abbreviated && (
            <p className='text-muted-foreground text-sm'>
              {t(
                'Showing a summary. Enter a field path or download the full JSON.'
              )}
            </p>
          )}
          <pre className='bg-muted max-h-[32rem] overflow-auto rounded-md p-3 text-xs break-all whitespace-pre-wrap'>
            {result.data.text}
          </pre>
        </>
      )}
      <div className='flex gap-2'>
        <Button
          variant='outline'
          disabled={download.isPending}
          onClick={() => download.mutate(props.id)}
        >
          {t('Download full JSON')}
        </Button>
        {result.data && !result.data.abbreviated && (
          <CopyButton value={result.data.text} />
        )}
      </div>
      {download.isError && (
        <p role='alert' className='text-destructive text-sm'>
          {getServerErrorMessage(download.error)}
        </p>
      )}
    </>
  )
}
