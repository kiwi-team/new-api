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
import { toast } from 'sonner'

import { ErrorState } from '@/components/error-state'
import { LearnMore } from '@/components/learn-more'
import { LoadingState } from '@/components/loading-state'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select'
import { PopoverDescription, PopoverTitle } from '@/components/ui/popover'
import {
  SettingsForm,
  SettingsFormGrid,
  SettingsSwitchField,
} from '@/features/system-settings/components/settings-form-layout'
import { SettingsPageFormActions } from '@/features/system-settings/components/settings-page-context'
import { SettingsSection } from '@/features/system-settings/components/settings-section'
import { ROLE } from '@/lib/roles'
import { getServerErrorMessage } from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import { alertRequest, type AlertPolicy } from '../api'

function PolicyHelp(props: { label: string; description: string }) {
  const { t } = useTranslation()
  return (
    <LearnMore
      triggerProps={{
        type: 'button',
        'aria-label': `${t('Learn more')}: ${props.label}`,
        className: 'shrink-0 rounded-full',
      }}
      contentProps={{
        collisionPadding: 16,
        className: 'w-80 max-w-[calc(100vw-2rem)] p-4 leading-relaxed',
      }}
    >
      <PopoverTitle>{props.label}</PopoverTitle>
      <PopoverDescription>{props.description}</PopoverDescription>
    </LearnMore>
  )
}

export function AlertPolicySection() {
  const root = useAuthStore(
    (state) => state.auth.user?.role === ROLE.SUPER_ADMIN
  )
  const query = useQuery({
    queryKey: ['alerts', 'settings'],
    queryFn: () => alertRequest<AlertPolicy>('settings'),
    enabled: root,
    refetchOnWindowFocus: false,
  })
  if (!root) return null
  if (query.isPending) return <LoadingState />
  if (query.isError) return <ErrorState onRetry={() => void query.refetch()} />
  return <PolicyForm key={query.data.revision} initial={query.data} />
}

function PolicyForm({ initial }: { initial: AlertPolicy }) {
  const { t } = useTranslation()
  const client = useQueryClient()
  const form = useRef<HTMLFormElement>(null)
  const [enabled, setEnabled] = useState(initial.mode !== 'off')
  const [separateLogDatabase, setSeparateLogDatabase] = useState(
    initial.isolated_log_storage
  )
  const mutation = useMutation({
    mutationFn: (policy: AlertPolicy) =>
      alertRequest<AlertPolicy>('settings', 'PUT', policy),
    onSuccess: (data) => {
      client.setQueryData(['alerts', 'settings'], data)
      void client.invalidateQueries({ queryKey: ['alerts', 'catalog'] })
      toast.success(t('Saved'))
    },
    onError: (error) => toast.error(getServerErrorMessage(error)),
  })
  const collectionLabel = t('Enable alert collection')
  const databaseLabel = t('A separate log database is configured for alerts')
  const modeLabel = t('Allowed behavior for all alert rules')
  const channelsLabel = t('Diagnostic sample channel IDs')
  const fields = [
    {
      name: 'retention_hours',
      label: t('Retention (hours)'),
      description: t(
        'How long to keep alert history. The default is 72 hours (3 days). Shortening this period makes older records eligible for cleanup.'
      ),
      value: initial.retention_hours,
      min: 1,
      step: '1',
    },
    {
      name: 'cleanup_interval_minutes',
      label: t('Cleanup interval (minutes)'),
      description: t(
        'How often PostgreSQL, MySQL and SQLite clean up expired history in batches. The default is 60 minutes. ClickHouse uses its own TTL schedule.'
      ),
      value: initial.cleanup_interval_minutes,
      min: 1,
      step: '1',
    },
    {
      name: 'sample_percent',
      label: t('Diagnostic detail sampling (%)'),
      description: t(
        'Samples completed calls on the listed channels to record their model, outcome and latency. At 0%, rules still count matching calls. Even at 100%, each instance saves at most 16 samples per outcome and 64 in total per minute.'
      ),
      value: initial.sample_bps / 100,
      min: 0,
      step: '0.01',
      max: 100,
    },
  ]
  return (
    <SettingsSection title={t('Alert center')}>
      <SettingsForm
        ref={form}
        onSubmit={(event) => {
          event.preventDefault()
          const data = new FormData(event.currentTarget)
          const ids = String(data.get('channels') ?? '')
            .split(',')
            .map((v) => v.trim())
            .filter(Boolean)
            .map(Number)
          if (!ids.every((id) => Number.isSafeInteger(id) && id > 0)) {
            toast.error(t('Invalid parameters'))
            return
          }
          mutation.mutate({
            revision: initial.revision,
            isolated_log_storage: separateLogDatabase,
            mode: enabled ? (data.get('mode') as AlertPolicy['mode']) : 'off',
            retention_hours: Number(data.get('retention_hours')),
            cleanup_interval_minutes: Number(
              data.get('cleanup_interval_minutes')
            ),
            sample_channel_ids: ids,
            sample_bps: Math.round(Number(data.get('sample_percent')) * 100),
          })
        }}
      >
        <SettingsPageFormActions
          onSave={() => form.current?.requestSubmit()}
          isSaving={mutation.isPending}
        />
        <SettingsSwitchField
          controlId='alert-enabled'
          label={collectionLabel}
          labelHelp={
            <PolicyHelp
              label={collectionLabel}
              description={t(
                'Turns alert collection and rule evaluation on or off across all instances. When off, you can still view rules and history and delete history by time range.'
              )}
            />
          }
          checked={enabled}
          onCheckedChange={setEnabled}
        />
        <SettingsSwitchField
          controlId='alert-log-database'
          label={databaseLabel}
          labelHelp={
            <PolicyHelp
              label={databaseLabel}
              description={t(
                'Enable this after configuring LOG_SQL_DSN. The gateway checks the database connection before starting collection. This switch does not create a database.'
              )}
            />
          }
          description={t(
            'Use different databases for business data and alert logs. On the same PostgreSQL or MySQL instance, the two databases can share CPU and disk.'
          )}
          checked={separateLogDatabase}
          onCheckedChange={setSeparateLogDatabase}
        />
        <SettingsFormGrid>
          <div className='grid gap-2'>
            <div className='flex items-center gap-1.5'>
              <Label htmlFor='alert-mode'>{modeLabel}</Label>
              <PolicyHelp
                label={modeLabel}
                description={t(
                  'Observe mode records rule matches. Notification mode also sends messages to the targets chosen in each rule. Automatic action mode additionally permits actions enabled in a rule, such as disabling a channel.'
                )}
              />
            </div>
            <NativeSelect
              id='alert-mode'
              name='mode'
              aria-describedby='alert-routing-delay'
              defaultValue={initial.mode === 'off' ? 'observe' : initial.mode}
              disabled={!enabled}
            >
              <NativeSelectOption value='observe'>
                {t('Observe only')}
              </NativeSelectOption>
              <NativeSelectOption value='notify'>
                {t('Notifications')}
              </NativeSelectOption>
              <NativeSelectOption value='actions'>
                {t('Notifications and automatic actions')}
              </NativeSelectOption>
            </NativeSelect>
            <p
              id='alert-routing-delay'
              className='text-muted-foreground text-sm'
            >
              {t(
                'Gateway instances cache routing eligibility for up to 30 seconds. Manually pausing a model takes at least 30 seconds.'
              )}{' '}
              {t(
                'After the wait, a worker rechecks the rule on a later cycle and applies automatic isolation only if the condition still holds. Feishu notifications can be sent independently during the wait.'
              )}
            </p>
          </div>
          {fields.map((f) => (
            <div key={f.name} className='grid gap-2'>
              <div className='flex items-center gap-1.5'>
                <Label htmlFor={f.name}>{f.label}</Label>
                <PolicyHelp label={f.label} description={f.description} />
              </div>
              <Input
                id={f.name}
                name={f.name}
                type='number'
                min={f.min}
                max={f.max}
                step={f.step}
                required
                defaultValue={f.value}
              />
            </div>
          ))}
          <div className='grid gap-2'>
            <div className='flex items-center gap-1.5'>
              <Label htmlFor='sample-channels'>{channelsLabel}</Label>
              <PolicyHelp
                label={channelsLabel}
                description={t(
                  'Enter upstream channel IDs separated by commas, for example 5, 7. Leave blank to save no diagnostic samples. Each rule chooses its own monitored channels and notification targets.'
                )}
              />
            </div>
            <Input
              id='sample-channels'
              name='channels'
              placeholder='5, 7'
              defaultValue={initial.sample_channel_ids?.join(', ')}
            />
          </div>
        </SettingsFormGrid>
        {mutation.isError && (
          <ErrorState
            description={getServerErrorMessage(mutation.error)}
            onRetry={() =>
              void client.invalidateQueries({
                queryKey: ['alerts', 'settings'],
              })
            }
          />
        )}
      </SettingsForm>
    </SettingsSection>
  )
}
