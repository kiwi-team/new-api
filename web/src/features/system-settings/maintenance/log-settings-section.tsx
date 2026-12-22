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
import { zodResolver } from '@hookform/resolvers/zod'
import { useEffect, useId, useMemo } from 'react'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import * as z from 'zod'

import {
  Form,
  FormControl,
  FormDescription,
  FormField,
  FormItem,
  FormLabel,
  FormMessage,
} from '@/components/ui/form'
import { Input } from '@/components/ui/input'
import { Separator } from '@/components/ui/separator'
import { Switch } from '@/components/ui/switch'

import {
  SettingsControlGroup,
  SettingsForm,
  SettingsFormGrid,
  SettingsSwitchContent,
  SettingsSwitchField,
  SettingsSwitchItem,
} from '../components/settings-form-layout'
import { SettingsPageFormActions } from '../components/settings-page-context'
import { SettingsSection } from '../components/settings-section'
import { useUpdateOption } from '../hooks/use-update-option'
import { safeNumberFieldProps } from '../utils/numeric-field'
import { HistoryLogCleanup } from './history-log-cleanup'
import { ServerLogFiles } from './server-log-files'

const logSettingsSchema = z.object({
  LogConsumeEnabled: z.boolean(),
  SAVE_ERROR_LOG: z.boolean(),
  SAVE_REQUEST_RESPONSE: z.boolean(),
  SAVE_REQUEST_HEADERS: z.boolean(),
  UserLogQueryLimitDays: z.number().int().min(1).max(3650),
  log_setting: z.object({
    user_export_enabled: z.boolean(),
    max_range_days: z.number().int().min(1),
  }),
  system_task_setting: z.object({
    retention_days: z.number().int().min(1),
  }),
})

type LogSettingsFormValues = z.infer<typeof logSettingsSchema>

type LogSettingsSectionProps = {
  defaultValues: {
    UserLogQueryLimitDays: number
    LogConsumeEnabled: boolean
    SAVE_ERROR_LOG: boolean
    SAVE_REQUEST_RESPONSE: boolean
    SAVE_REQUEST_HEADERS: boolean
    'log_setting.user_export_enabled': boolean
    'log_setting.max_range_days': number
    'system_task_setting.retention_days': number
  }
}

export function LogSettingsSection(props: LogSettingsSectionProps) {
  const { t } = useTranslation()
  const updateOption = useUpdateOption()
  const recordingTitleId = useId()
  const searchTitleId = useId()
  const taskHistoryTitleId = useId()
  const formDefaults = useMemo<LogSettingsFormValues>(
    () => ({
      UserLogQueryLimitDays: props.defaultValues.UserLogQueryLimitDays,
      LogConsumeEnabled: props.defaultValues.LogConsumeEnabled,
      SAVE_ERROR_LOG: props.defaultValues.SAVE_ERROR_LOG,
      SAVE_REQUEST_RESPONSE: props.defaultValues.SAVE_REQUEST_RESPONSE,
      SAVE_REQUEST_HEADERS: props.defaultValues.SAVE_REQUEST_HEADERS,
      log_setting: {
        user_export_enabled:
          props.defaultValues['log_setting.user_export_enabled'],
        max_range_days: props.defaultValues['log_setting.max_range_days'],
      },
      system_task_setting: {
        retention_days:
          props.defaultValues['system_task_setting.retention_days'],
      },
    }),
    [props.defaultValues]
  )
  const form = useForm<LogSettingsFormValues>({
    resolver: zodResolver(logSettingsSchema),
    defaultValues: formDefaults,
  })

  useEffect(() => {
    form.reset(formDefaults)
  }, [formDefaults, form])

  const onSubmit = async (values: LogSettingsFormValues) => {
    const changes = [
      ['LogConsumeEnabled', values.LogConsumeEnabled],
      ['SAVE_ERROR_LOG', values.SAVE_ERROR_LOG],
      ['SAVE_REQUEST_RESPONSE', values.SAVE_REQUEST_RESPONSE],
      ['SAVE_REQUEST_HEADERS', values.SAVE_REQUEST_HEADERS],
      ['UserLogQueryLimitDays', values.UserLogQueryLimitDays],
      [
        'log_setting.user_export_enabled',
        values.log_setting.user_export_enabled,
      ],
      ['log_setting.max_range_days', values.log_setting.max_range_days],
      [
        'system_task_setting.retention_days',
        values.system_task_setting.retention_days,
      ],
    ] as const
    for (const [key, value] of changes) {
      if (value === props.defaultValues[key]) continue
      await updateOption.mutateAsync({ key, value })
    }
  }

  return (
    <SettingsSection title={t('Log Maintenance')} className='gap-6'>
      <Form {...form}>
        <SettingsForm onSubmit={form.handleSubmit(onSubmit)}>
          <SettingsPageFormActions
            onSave={form.handleSubmit(onSubmit)}
            isSaving={updateOption.isPending}
            saveLabel='Save log settings'
          />
          <div
            role='group'
            aria-labelledby={recordingTitleId}
            className='flex min-w-0 flex-col gap-4'
          >
            <h4 id={recordingTitleId} className='font-medium'>
              {t('Log recording')}
            </h4>
            {(
              [
                {
                  name: 'LogConsumeEnabled',
                  label: t('Record quota usage'),
                  description: t(
                    'Track per-request consumption to power usage analytics. Keeping this on increases database writes.'
                  ),
                },
                {
                  name: 'SAVE_ERROR_LOG',
                  label: t('Save error logs'),
                  description: t(
                    'Record failed attempts separately. The final failure may include the request body.'
                  ),
                },
                {
                  name: 'SAVE_REQUEST_RESPONSE',
                  label: t('Save request and response bodies'),
                  description: t(
                    'Include prompts, files and model output in usage logs. These may contain sensitive data.'
                  ),
                },
                {
                  name: 'SAVE_REQUEST_HEADERS',
                  label: t('Save request headers'),
                  description: t(
                    'Include client request headers in usage and error logs.'
                  ),
                },
              ] as const
            ).map((option) => (
              <FormField
                key={option.name}
                control={form.control}
                name={option.name}
                render={({ field }) => (
                  <SettingsSwitchField
                    controlId={`${recordingTitleId}-${option.name}`}
                    label={option.label}
                    description={option.description}
                    checked={field.value}
                    onCheckedChange={field.onChange}
                  />
                )}
              />
            ))}
          </div>

          <SettingsControlGroup>
            <FormField
              control={form.control}
              name='UserLogQueryLimitDays'
              render={({ field }) => (
                <div className='space-y-2'>
                  <FormLabel>{t('User log query range')}</FormLabel>
                  <FormDescription>
                    {t(
                      'Non-admin users can query only logs from the most recent configured number of days.'
                    )}
                  </FormDescription>
                  <div className='flex items-center gap-2'>
                    <FormControl>
                      <Input
                        className='w-32'
                        type='number'
                        min={1}
                        max={3650}
                        step={1}
                        value={field.value}
                        onChange={(event) =>
                          field.onChange(Number(event.target.value))
                        }
                      />
                    </FormControl>
                    <span className='text-muted-foreground text-sm'>
                      {t('days')}
                    </span>
                  </div>
                  <FormMessage />
                </div>
              )}
            />
          </SettingsControlGroup>

          <Separator />

          <div
            role='group'
            aria-labelledby={searchTitleId}
            className='flex min-w-0 flex-col gap-4'
          >
            <h4 id={searchTitleId} className='font-medium'>
              {t('Log search and export')}
            </h4>
            <SettingsFormGrid>
              <FormField
                control={form.control}
                name='log_setting.user_export_enabled'
                render={({ field }) => (
                  <SettingsSwitchItem>
                    <SettingsSwitchContent>
                      <FormLabel>{t('Allow users to export logs')}</FormLabel>
                      <FormDescription>
                        {t(
                          'Users can download their own logs from the usage log page. Administrators can always export.'
                        )}
                      </FormDescription>
                    </SettingsSwitchContent>
                    <FormControl>
                      <Switch
                        checked={field.value}
                        onCheckedChange={field.onChange}
                      />
                    </FormControl>
                    <FormMessage />
                  </SettingsSwitchItem>
                )}
              />
              <FormField
                control={form.control}
                name='log_setting.max_range_days'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t('Longest log time range (days)')}</FormLabel>
                    <FormControl>
                      <Input
                        type='number'
                        min={1}
                        step={1}
                        {...safeNumberFieldProps(field)}
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        'The longest time range a user can view at once in the logs and on the dashboard, and the longest range any export can cover.'
                      )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />
            </SettingsFormGrid>
          </div>

          <Separator />

          <div
            role='group'
            aria-labelledby={taskHistoryTitleId}
            className='flex min-w-0 flex-col gap-4'
          >
            <h4 id={taskHistoryTitleId} className='font-medium'>
              {t('System task records')}
            </h4>
            <SettingsFormGrid>
              <FormField
                control={form.control}
                name='system_task_setting.retention_days'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t('Keep finished tasks for (days)')}</FormLabel>
                    <FormControl>
                      <Input
                        type='number'
                        min={1}
                        step={1}
                        placeholder='30'
                        {...safeNumberFieldProps(field)}
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        'Finished system tasks older than this are deleted automatically every day.'
                      )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />
            </SettingsFormGrid>
          </div>
        </SettingsForm>
      </Form>

      <Separator />

      <HistoryLogCleanup />

      <Separator />

      <ServerLogFiles />
    </SettingsSection>
  )
}
