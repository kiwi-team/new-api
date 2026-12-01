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
import type { ColumnDef } from '@tanstack/react-table'
import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import {
  DataTablePagination,
  DataTableView,
  StaticRowActions,
  useDataTable,
} from '@/components/data-table'
import { Dialog } from '@/components/dialog'
import { ErrorState } from '@/components/error-state'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import { api } from '@/lib/api'
import { handleServerError } from '@/lib/handle-server-error'
import { requireServerSuccess } from '@/lib/server-error-message'

import type { SystemOption, UpdateOptionResponse } from '../types'

type StoredOption = SystemOption & { read_only: boolean; can_delete: boolean }
type OptionPage = { items: StoredOption[]; total: number; page: number }
type Editor = { mode: 'create' | 'edit' | 'view' | 'delete' } & SystemOption
const emptyRows: StoredOption[] = []
const recordsUrl = '/api/option/records'

export function StoredOptionsSection() {
  const { t } = useTranslation()
  const client = useQueryClient()
  const [input, setInput] = useState('')
  const [keyword, setKeyword] = useState('')
  const [pagination, setPagination] = useState({ pageIndex: 0, pageSize: 20 })
  const [editor, setEditor] = useState<Editor | null>(null)
  const records = useQuery({
    queryKey: ['stored-options', keyword, pagination],
    queryFn: async ({ signal }) => {
      const res = await api.post<UpdateOptionResponse & { data: OptionPage }>(
        `${recordsUrl}/search`,
        { keyword },
        {
          signal,
          params: {
            p: pagination.pageIndex + 1,
            page_size: pagination.pageSize,
          },
        }
      )
      return requireServerSuccess(res.data).data
    },
    gcTime: 0,
  })
  const actualPage = records.data?.page
  useEffect(() => {
    if (actualPage !== undefined && actualPage !== pagination.pageIndex + 1) {
      setPagination((previous) => ({ ...previous, pageIndex: actualPage - 1 }))
    }
  }, [actualPage, pagination.pageIndex])

  const mutation = useMutation({
    mutationFn: async (entry: Editor) => {
      const body = { key: entry.key, value: entry.value }
      let res
      switch (entry.mode) {
        case 'create':
          res = await api.post<UpdateOptionResponse>(recordsUrl, body)
          break
        case 'edit':
          res = await api.put<UpdateOptionResponse>(recordsUrl, body)
          break
        case 'delete':
          res = await api.delete<UpdateOptionResponse>(recordsUrl, {
            data: { key: entry.key },
          })
          break
        case 'view':
          return
      }
      requireServerSuccess(res.data)
    },
    onSuccess: () => {
      setEditor(null)
      void client.invalidateQueries({ queryKey: ['stored-options'] })
      void client.invalidateQueries({ queryKey: ['system-options'] })
      void client.invalidateQueries({ queryKey: ['status'] })
      toast.success(t('Setting updated successfully'))
    },
    onError: (error) => handleServerError(error),
  })
  const columns: ColumnDef<StoredOption>[] = [
    {
      accessorKey: 'key',
      header: t('Configuration key'),
      cell: ({ row }) => (
        <span className='block truncate font-mono' title={row.original.key}>
          {row.original.key}
        </span>
      ),
    },
    {
      accessorKey: 'value',
      header: t('Value'),
      cell: ({ row }) =>
        /token|secret|key$|password/i.test(row.original.key) ? (
          '••••••'
        ) : (
          <span className='block truncate font-mono'>
            {row.original.value.slice(0, 150)}
          </span>
        ),
    },
    {
      id: 'actions',
      header: t('Actions'),
      cell: ({ row: { original } }) =>
        original.read_only ? (
          <Button
            variant='ghost'
            size='sm'
            onClick={() => setEditor({ ...original, mode: 'view' })}
          >
            {t('View')}
          </Button>
        ) : (
          <StaticRowActions
            editLabel={t('Edit')}
            deleteLabel={t('Delete')}
            menuLabel={t('Actions')}
            onEdit={() => setEditor({ ...original, mode: 'edit' })}
            onDelete={
              original.can_delete
                ? () => setEditor({ ...original, mode: 'delete' })
                : undefined
            }
          />
        ),
    },
  ]
  const { table } = useDataTable({
    data: records.data?.items ?? emptyRows,
    columns,
    getRowId: (row) => row.key,
    manualPagination: true,
    pagination,
    onPaginationChange: setPagination,
    totalCount: records.data?.total ?? 0,
  })
  const close = () => {
    if (!mutation.isPending) setEditor(null)
  }
  return (
    <div className='space-y-4'>
      <div className='flex flex-wrap justify-between gap-2'>
        <form
          className='flex min-w-0 flex-1 items-center gap-2'
          onSubmit={(event) => {
            event.preventDefault()
            setPagination((previous) => ({ ...previous, pageIndex: 0 }))
            setKeyword(input)
          }}
        >
          <Input
            type='search'
            className='max-w-sm'
            aria-label={t('Search by key or value')}
            placeholder={t('Search by key or value')}
            value={input}
            onChange={(event) => setInput(event.target.value)}
          />
          <Button type='submit' variant='outline'>
            {t('Search')}
          </Button>
        </form>
        <Button
          onClick={() => setEditor({ mode: 'create', key: '', value: '' })}
        >
          {t('Add configuration')}
        </Button>
      </div>
      {records.isError ? (
        <ErrorState
          title={t('Failed to load settings')}
          onRetry={() => void records.refetch()}
        />
      ) : (
        <>
          <DataTableView
            table={table}
            isLoading={records.isLoading}
            tableClassName='table-fixed'
            getColumnClassName={(id) =>
              id === 'actions' ? 'w-24 text-end' : undefined
            }
            emptyTitle={t('No results found')}
          />
          <DataTablePagination table={table} />
        </>
      )}
      {editor && editor.mode !== 'delete' && (
        <Dialog
          open
          onOpenChange={(open) => {
            if (!open) close()
          }}
          title={editor.mode === 'create' ? t('Add configuration') : editor.key}
          description={
            editor.mode === 'view'
              ? t('This configuration is managed separately')
              : undefined
          }
          footer={
            <>
              <Button
                variant='outline'
                onClick={close}
                disabled={mutation.isPending}
              >
                {editor.mode === 'view' ? t('Close') : t('Cancel')}
              </Button>
              {editor.mode !== 'view' && (
                <Button
                  type='submit'
                  form='stored-option-form'
                  disabled={mutation.isPending || !editor.key.trim()}
                >
                  {t('Save')}
                </Button>
              )}
            </>
          }
        >
          <form
            id='stored-option-form'
            className='grid gap-4'
            onSubmit={(event) => {
              event.preventDefault()
              if (editor.mode !== 'view' && !mutation.isPending) {
                mutation.mutate(editor)
              }
            }}
          >
            {editor.mode === 'create' && (
              <div className='grid gap-2'>
                <Label htmlFor='stored-option-key'>
                  {t('Configuration key')}
                </Label>
                <Input
                  id='stored-option-key'
                  required
                  value={editor.key}
                  onChange={(event) =>
                    setEditor({ ...editor, key: event.target.value })
                  }
                />
              </div>
            )}
            <div className='grid gap-2'>
              <Label htmlFor='stored-option-value'>{t('Value')}</Label>
              <Textarea
                id='stored-option-value'
                className='min-h-32 font-mono'
                value={editor.value}
                readOnly={editor.mode === 'view'}
                onChange={(event) =>
                  setEditor({ ...editor, value: event.target.value })
                }
              />
            </div>
          </form>
        </Dialog>
      )}
      {editor?.mode === 'delete' && (
        <ConfirmDialog
          open
          onOpenChange={(open) => {
            if (!open) close()
          }}
          destructive
          title={t('Delete configuration')}
          desc={t('Delete the stored value for “{{key}}”?', {
            key: editor.key,
          })}
          confirmText={t('Delete')}
          isLoading={mutation.isPending}
          handleConfirm={() => mutation.mutate(editor)}
        />
      )}
    </div>
  )
}
