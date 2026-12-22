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
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { DateTimePicker } from '@/components/datetime-picker'
import { Dialog } from '@/components/dialog'
import { ErrorState } from '@/components/error-state'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { getProjectAllocations } from '../api'
import {
  billingTime,
  commitRefund,
  previewRefund,
  refundPreset,
  refundSchema,
  refundTimestamp,
  refundUSD,
  type RefundForm,
} from '../lib/refunds'
import { RefundTable } from './refund-table'

type Props = { uid: string; onClose: () => void; onSaved: () => void }

export function UIDRefundDialog(props: Props) {
  const role = useAuthStore((state) => state.auth.user?.role)
  if (role !== ROLE.SUPER_ADMIN) return null
  return <RefundEditor key={props.uid} {...props} />
}

function RefundEditor(props: Props) {
  const { t } = useTranslation()
  const client = useQueryClient()
  const [history, setHistory] = useState(false)
  const [date, setSelectedDate] = useState<Date | undefined>(() =>
    refundPreset('today')
  )
  const {
    register,
    handleSubmit,
    formState: { errors },
  } = useForm<RefundForm>({
    resolver: zodResolver(refundSchema),
    defaultValues: { allocation_id: 0, amount_usd: '', reason: '' },
    shouldUnregister: false,
  })
  const allocations = useQuery({
    queryKey: ['client-user-quota', 'project-allocations', props.uid],
    queryFn: () => getProjectAllocations(props.uid),
    enabled: !history,
  })
  const preview = useMutation({ mutationFn: previewRefund })
  const commit = useMutation({
    mutationFn: commitRefund,
    onSuccess: (receipt) => {
      for (const key of [
        'uid-refunds',
        'client-user-quota',
        'project-budget',
        'logs',
        'usage-logs-stats',
        'quota-statistics',
        'dashboard',
        'audit',
      ]) {
        void client.invalidateQueries({ queryKey: [key] })
      }
      toast.success(
        receipt.log_pending
          ? t('Refund saved. Log delivery is pending.')
          : t('UID refund saved')
      )
      props.onSaved()
    },
  })
  const result = preview.data
  const busy = preview.isPending || commit.isPending
  const [future, setFuture] = useState(false)
  const setDate = (next: Date | undefined) => {
    setSelectedDate(next)
    setFuture(!!next && refundTimestamp(next) > Date.now() / 1000)
  }
  const target = result?.preview.refund
  return (
    <>
      <Dialog
        open
        onOpenChange={(open) => {
          if (!open && !busy) props.onClose()
        }}
        title={`${history ? t('Refund history') : t('UID consumption refund')} · ${props.uid}`}
        description={
          history
            ? undefined
            : t(
                'The refund applies to the selected billing month. Wallet and API key balances stay unchanged.'
              )
        }
        contentClassName={history ? 'sm:max-w-5xl' : 'sm:max-w-lg'}
        contentHeight='auto'
        bodyClassName='space-y-4'
        footer={
          <>
            <Button
              type='button'
              variant='outline'
              disabled={busy}
              onClick={() => setHistory(!history)}
            >
              {history ? t('Back') : t('Refund history')}
            </Button>
            {!history && (
              <Button
                type='submit'
                form='uid-refund-form'
                disabled={
                  busy ||
                  !date ||
                  future ||
                  allocations.isPending ||
                  allocations.isError
                }
              >
                {t('Preview')}
              </Button>
            )}
          </>
        }
      >
        {history ? (
          <RefundTable uid={props.uid} />
        ) : (
          <form
            id='uid-refund-form'
            className='space-y-4'
            onSubmit={handleSubmit((values) => {
              if (!date || future || busy || !allocations.isSuccess) return
              preview.mutate({
                ...values,
                uid: props.uid,
                created_at: refundTimestamp(date),
              })
            })}
          >
            <div className='grid gap-1.5'>
              <Label htmlFor='refund-allocation'>{t('Budget')}</Label>
              <NativeSelect
                id='refund-allocation'
                className='w-full'
                {...register('allocation_id', { valueAsNumber: true })}
              >
                <NativeSelectOption value={0}>
                  {t('Non-project')}
                </NativeSelectOption>
                {allocations.data?.map((a) => (
                  <NativeSelectOption
                    key={a.allocation_id}
                    value={a.allocation_id}
                  >
                    {a.project_name} / {a.plan_name} #{a.plan_id}
                  </NativeSelectOption>
                ))}
              </NativeSelect>
              {allocations.isError && (
                <ErrorState onRetry={() => void allocations.refetch()} />
              )}
            </div>
            <div className='grid gap-1.5'>
              <Label htmlFor='refund-amount'>{t('Refund amount (USD)')}</Label>
              <Input
                id='refund-amount'
                inputMode='decimal'
                required
                aria-invalid={!!errors.amount_usd}
                {...register('amount_usd')}
              />
              {errors.amount_usd && (
                <p role='alert' className='text-destructive text-sm'>
                  {t(
                    'Enter a positive USD amount within the refundable balance and quota precision'
                  )}
                </p>
              )}
            </div>
            <div className='grid gap-1.5'>
              <Label>{t('Refund time (UTC+8)')}</Label>
              <DateTimePicker value={date} onChange={setDate} />
              <div className='flex gap-2'>
                <Button
                  type='button'
                  variant='outline'
                  size='sm'
                  onClick={() => setDate(refundPreset('today'))}
                >
                  {t('Today')}
                </Button>
                <Button
                  type='button'
                  variant='outline'
                  size='sm'
                  onClick={() => setDate(refundPreset('yesterday'))}
                >
                  {t('Yesterday')}
                </Button>
                <Button
                  type='button'
                  variant='outline'
                  size='sm'
                  onClick={() => setDate(refundPreset('lastMonday'))}
                >
                  {t('Last Monday')}
                </Button>
              </div>
              {future && (
                <p role='alert' className='text-destructive text-sm'>
                  {t('Select a refund time that is not in the future')}
                </p>
              )}
            </div>
            <div className='grid gap-1.5'>
              <Label htmlFor='refund-reason'>{t('Reason')}</Label>
              <Input
                id='refund-reason'
                maxLength={500}
                required
                aria-invalid={!!errors.reason}
                {...register('reason')}
              />
              {errors.reason && (
                <p role='alert' className='text-destructive text-sm'>
                  {t('Reason is required')}
                </p>
              )}
            </div>
          </form>
        )}
      </Dialog>
      {result && target && (
        <ConfirmDialog
          open
          onOpenChange={(open) => {
            if (!open && !commit.isPending) preview.reset()
          }}
          title={t('Confirm refund')}
          isLoading={commit.isPending}
          confirmText={t('Refund')}
          desc={
            <div className='space-y-2'>
              <p>
                {props.uid} ·{' '}
                {target.project_name
                  ? `${target.project_name} #${target.plan_id}`
                  : t('Non-project')}{' '}
                · <strong>{refundUSD(target.refund_quota)}</strong>
              </p>
              <p>
                {t('Refund time (UTC+8)')} {billingTime(target.created_at)}
              </p>
              <p>
                {t('Selected budget usage')}{' '}
                {refundUSD(result.preview.scope_used)} →{' '}
                {refundUSD(result.preview.scope_used - target.refund_quota)}
              </p>
              <p>
                {t('UID usage for the selected month')}{' '}
                {refundUSD(result.preview.monthly_used)} →{' '}
                {refundUSD(result.preview.monthly_used - target.refund_quota)}
              </p>
              <p className='wrap-anywhere'>{result.request.reason}</p>
            </div>
          }
          handleConfirm={() => commit.mutate(result.request)}
        />
      )}
    </>
  )
}
