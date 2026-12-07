import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { PasswordInput } from '@/components/password-input'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select'
import {
  SecureVerificationDialog,
  useSecureVerification,
} from '@/features/auth/secure-verification'
import { api } from '@/lib/api'
import { handleServerError } from '@/lib/handle-server-error'
import { requireServerSuccess } from '@/lib/server-error-message'

const endpoint = '/api/option/object_storage'
const queryKey = ['object-storage']
const empty = {
  id: '',
  name: '',
  driver: 'aws-s3',
  region: '',
  bucket: '',
  prefix: '',
  api_endpoint: '',
  delivery_base_url: '',
  credential_mode: 'role',
  path_style: false,
}
type Config = typeof empty
type Version = Config & { configured: boolean }
type Target = { id: string; draft: Version | null; published: Version | null }
type View = {
  revision: number
  active: string
  targets: Target[]
  drivers: {
    id: string
    label: string
    credential_modes: string[]
    supports_path_style: boolean
  }[]
}
type Editor = {
  target: Config
  revision: number
  locked: boolean
  configured: boolean
  action: string
  ak: string
  sk: string
}
type Operation = 'save' | 'test' | 'activate' | 'disable'
type Change = { action: Operation; body: Record<string, unknown> }

export function ObjectStorageSection() {
  const { t } = useTranslation()
  const client = useQueryClient()
  const verification = useSecureVerification()
  const [editor, setEditor] = useState<Editor | null>(null)
  const [confirm, setConfirm] = useState<Change | null>(null)
  const query = useQuery({
    queryKey,
    gcTime: 0,
    queryFn: async ({ signal }): Promise<View> => {
      // React Query owns cancellation and deduplication for this request.
      const res = await api.get(endpoint, { signal, disableDuplicate: true })
      return requireServerSuccess(res.data).data
    },
    refetchInterval: 30000,
  })
  const mutation = useMutation({
    gcTime: 0,
    mutationFn: async ({ action, body }: Change) => {
      const replace =
        action === 'save' && body.credential_action === 'replace' && editor
      const raw = JSON.stringify(
        replace
          ? {
              ...body,
              credentials: { access_key: editor.ak, secret_key: editor.sk },
            }
          : body
      )
      const headers: Record<string, string> = {
        'Content-Type': 'application/json',
      }
      if (action === 'activate' || action === 'disable') {
        const { md } = await import('node-forge')
        const change_hash = md.sha256
          .create()
          .update(`${action}\n${raw}`, 'utf8')
          .digest()
          .toHex()
        const proof = await verification.requestVerification({
          scope: 'object_storage.manage',
          context: { change_hash },
        })
        if (!proof) return
        headers['X-Security-Proof'] = proof.proof_token
      }
      const config = { headers }
      const res =
        action === 'save'
          ? await api.put(endpoint, raw, config)
          : await api.post(`${endpoint}/${action}`, raw, config)
      requireServerSuccess(res.data)
      if (action === 'save') setEditor(null)
      toast.success(
        action === 'test'
          ? t('Storage read/write test passed')
          : t('Setting updated successfully')
      )
    },
    onSettled: () => client.invalidateQueries({ queryKey }),
    onError: (error) => handleServerError(error),
  })
  if (query.isLoading) return <LoadingState />
  const view = query.data
  if (!view) return <ErrorState onRetry={() => void query.refetch()} />
  function edit(row?: Target) {
    if (!view) return
    const v = row?.draft ?? row?.published
    const target = { ...empty }
    if (v) {
      Object.assign(
        target,
        Object.fromEntries(
          Object.keys(empty).map((k) => [k, v[k as keyof Config]])
        )
      )
    }
    setEditor({
      target,
      revision: view.revision,
      locked: !!row?.published,
      configured: !!v?.configured,
      action: v?.configured ? 'keep' : 'replace',
      ak: '',
      sk: '',
    })
  }
  function field<K extends keyof Config>(key: K, value: Config[K]) {
    setEditor((prev) =>
      prev
        ? {
            ...prev,
            ...(key === 'driver'
              ? { configured: false, action: 'replace', ak: '', sk: '' }
              : {}),
            target: {
              ...prev.target,
              [key]: value,
              ...(key === 'driver' ? { path_style: false } : {}),
            },
          }
        : null
    )
  }
  const driver = view.drivers.find((d) => d.id === editor?.target.driver)
  const modeLabels: Record<string, string> = {
    role: t('Instance role'),
    static: t('Access key pair'),
  }
  const busy = mutation.isPending
  return (
    <>
      <div className='w-full min-w-0 shrink-0 space-y-5 text-sm wrap-anywhere'>
        <p className='text-muted-foreground'>
          {t(
            'Choose where new uploads are stored. Existing links keep their original target.'
          )}
        </p>
        <div className='flex flex-wrap items-center gap-3'>
          <strong>{t('Active target')}</strong>
          {view.targets.find((r) => r.id === view.active)?.published?.name ??
            t('Disabled')}
          <Button
            variant='outline'
            disabled={busy || !view.active}
            onClick={() =>
              setConfirm({
                action: 'disable',
                body: { revision: view.revision, id: '' },
              })
            }
          >
            {t('Disable')}
          </Button>
          <Button disabled={busy || !!editor} onClick={() => edit()}>
            {t('Add storage target')}
          </Button>
        </div>
        {view.targets.map((row) => {
          const v = row.draft ?? row.published
          if (!v) return null
          return (
            <div key={row.id} className='space-y-2 border-t pt-3'>
              <div className='font-medium'>{v.name}</div>
              <div className='text-muted-foreground text-sm break-all'>
                {v.driver} · {v.region} · {v.bucket}
                {v.prefix && `/${v.prefix}`}
                {row.draft && row.published && <> · {t('Draft')}</>}
              </div>
              <div className='flex flex-wrap gap-2'>
                <Button
                  size='sm'
                  variant='outline'
                  disabled={busy || !!editor}
                  onClick={() => edit(row)}
                >
                  {t('Edit')}
                </Button>
                <Button
                  size='sm'
                  variant='outline'
                  disabled={busy || !!editor}
                  onClick={() =>
                    mutation.mutate({
                      action: 'test',
                      body: { revision: view.revision, id: row.id },
                    })
                  }
                >
                  {t('Test read and write')}
                </Button>
                <Button
                  size='sm'
                  disabled={
                    busy || !!editor || (view.active === row.id && !row.draft)
                  }
                  onClick={() =>
                    setConfirm({
                      action: 'activate',
                      body: { revision: view.revision, id: row.id },
                    })
                  }
                >
                  {t('Activate')}
                </Button>
              </div>
            </div>
          )
        })}
        {editor && (
          <form
            className='grid gap-4 border-t pt-4 sm:grid-cols-2'
            onSubmit={(e) => {
              e.preventDefault()
              const role = editor.target.credential_mode === 'role'
              mutation.mutate({
                action: 'save',
                body: {
                  revision: editor.revision,
                  target: editor.target,
                  credential_action: role ? 'clear' : editor.action,
                },
              })
            }}
          >
            <Label htmlFor='storage-driver'>
              {t('Provider')}
              <NativeSelect
                id='storage-driver'
                value={editor.target.driver}
                disabled={editor.locked}
                onChange={(e) => field('driver', e.target.value)}
              >
                {view.drivers.map((d) => (
                  <NativeSelectOption key={d.id} value={d.id}>
                    {d.label}
                  </NativeSelectOption>
                ))}
              </NativeSelect>
            </Label>
            {(
              [
                ['name', t('Name')],
                ['region', t('Region')],
                ['bucket', t('Bucket')],
                ['prefix', t('Object key prefix')],
                ['api_endpoint', t('SDK endpoint (optional)')],
                [
                  'delivery_base_url',
                  t('Public delivery URL (blank for gateway)'),
                ],
              ] as const
            ).map(([key, label]) => (
              <div key={key} className='space-y-1'>
                <Label htmlFor={`storage-${key}`}>{label}</Label>
                <Input
                  id={`storage-${key}`}
                  value={editor.target[key]}
                  disabled={
                    editor.locked &&
                    ['bucket', 'region', 'prefix'].includes(key)
                  }
                  required={['name', 'bucket', 'region'].includes(key)}
                  onChange={(e) => field(key, e.target.value)}
                />
              </div>
            ))}
            {driver?.supports_path_style && (
              <Label>
                <Checkbox
                  checked={editor.target.path_style}
                  onCheckedChange={(checked) =>
                    field('path_style', checked === true)
                  }
                />
                {t('Path-style addressing')}
              </Label>
            )}
            <Label>
              {t('Credentials')}
              <NativeSelect
                value={editor.target.credential_mode}
                onChange={(e) => field('credential_mode', e.target.value)}
              >
                {driver?.credential_modes.map((mode) => (
                  <NativeSelectOption key={mode} value={mode}>
                    {modeLabels[mode] ?? mode}
                  </NativeSelectOption>
                ))}
              </NativeSelect>
            </Label>
            {editor.target.credential_mode === 'static' && (
              <>
                <Label>
                  {t('Access key pair')}
                  <NativeSelect
                    value={editor.action}
                    onChange={(e) =>
                      setEditor({
                        ...editor,
                        action: e.target.value,
                        ak: '',
                        sk: '',
                      })
                    }
                  >
                    {editor.configured && (
                      <NativeSelectOption value='keep'>
                        {t('Keep existing credentials')}
                      </NativeSelectOption>
                    )}
                    <NativeSelectOption value='replace'>
                      {t('Replace')}
                    </NativeSelectOption>
                  </NativeSelect>
                </Label>
                {editor.action === 'replace' && (
                  <>
                    {(['ak', 'sk'] as const).map((k) => (
                      <div className='space-y-1' key={k}>
                        <Label htmlFor={`storage-${k}`}>
                          {k === 'ak' ? t('Key ID') : t('Secret Key')}
                        </Label>
                        <PasswordInput
                          id={`storage-${k}`}
                          autoComplete='new-password'
                          required
                          value={editor[k]}
                          onChange={(e) =>
                            setEditor({ ...editor, [k]: e.target.value })
                          }
                        />
                      </div>
                    ))}
                  </>
                )}
              </>
            )}
            <div className='col-span-full flex gap-2'>
              <Button
                disabled={busy || editor.revision !== view.revision}
                type='submit'
              >
                {t('Save')}
              </Button>
              <Button
                disabled={busy}
                type='button'
                variant='outline'
                onClick={() => setEditor(null)}
              >
                {t('Cancel')}
              </Button>
              {editor.revision !== view.revision && (
                <span>{t('Storage configuration changed')}</span>
              )}
            </div>
          </form>
        )}
      </div>
      <ConfirmDialog
        open={confirm !== null}
        onOpenChange={(open) => {
          if (!open) setConfirm(null)
        }}
        title={confirm?.action === 'disable' ? t('Disable') : t('Activate')}
        desc={
          confirm?.action === 'activate'
            ? t(
                'The channel will be enabled after a successful read/write test.'
              )
            : t('This changes the destination for new uploads.')
        }
        handleConfirm={() => {
          if (confirm) mutation.mutate(confirm)
          setConfirm(null)
        }}
      />
      <SecureVerificationDialog {...verification.dialogProps} />
    </>
  )
}
