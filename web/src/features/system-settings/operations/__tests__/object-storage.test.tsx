import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { SectionPageLayout } from '@/components/layout'
import { api } from '@/lib/api'

import { ObjectStorageSection } from '../object-storage-section'

const { verify } = vi.hoisted(() => ({ verify: vi.fn() }))
vi.mock('@/features/auth/secure-verification', () => ({
  useSecureVerification: () => ({
    requestVerification: verify,
    dialogProps: {},
  }),
  SecureVerificationDialog: () => null,
}))
const originalAdapter = api.defaults.adapter
afterEach(() => {
  api.defaults.adapter = originalAdapter
  cleanup()
  vi.restoreAllMocks()
  verify.mockReset()
})

it('keeps the published AWS target active while saving and testing an OSS configuration without verification', async () => {
  const user = userEvent.setup()
  const config = {
    id: 'legacy-s3',
    name: 'Existing AWS bucket',
    driver: 'aws-s3',
    region: 'us-east-1',
    bucket: 'old-bucket',
    prefix: '',
    path_style: false,
    delivery_base_url: 'https://cdn.example',
    api_endpoint: '',
    credential_mode: 'static',
    configured: true,
  }
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        revision: 3,
        active: 'legacy-s3',
        targets: [
          { id: 'legacy-s3', published: config, draft: null },
          {
            id: 'other',
            draft: { ...config, id: 'other', name: 'Second bucket' },
            published: null,
          },
        ],
        drivers: [
          {
            id: 'aws-s3',
            label: 'AWS S3',
            credential_modes: ['static', 'role'],
            supports_path_style: true,
          },
          {
            id: 'aliyun-oss',
            label: 'Aliyun OSS',
            credential_modes: ['static', 'role'],
            supports_path_style: false,
          },
        ],
      },
    },
  })
  const put = vi
    .spyOn(api, 'put')
    .mockResolvedValue({ data: { success: true } })
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ObjectStorageSection />
    </QueryClientProvider>
  )
  await user.click(
    await screen.findByRole('button', { name: 'Add storage target' })
  )
  expect(screen.getAllByRole('button', { name: 'Activate' })[0]).toBeDisabled()
  await user.selectOptions(screen.getByLabelText('Provider'), 'aliyun-oss')
  expect(screen.queryByLabelText('Path-style addressing')).toBeNull()
  for (const [label, value] of [
    ['Name', 'Archive'],
    ['Region', 'cn-hangzhou'],
    ['Bucket', 'new-bucket'],
  ]) {
    fireEvent.change(screen.getByLabelText(label), { target: { value } })
  }
  const save = screen.getByRole('button', { name: 'Save' })
  await user.click(save)
  await waitFor(() => expect(put).toHaveBeenCalledOnce())
  const [path, raw, options] = put.mock.calls[0]
  expect(path).toBe('/api/option/object_storage')
  expect(JSON.parse(raw as string)).toMatchObject({
    revision: 3,
    target: {
      driver: 'aliyun-oss',
      bucket: 'new-bucket',
      credential_mode: 'role',
    },
    credential_action: 'clear',
  })
  expect(options?.headers?.['X-Security-Proof']).toBeUndefined()
  await user.click(
    screen.getAllByRole('button', { name: 'Test read and write' })[0]
  )
  await waitFor(() => expect(post).toHaveBeenCalledOnce())
  expect(post.mock.calls[0][0]).toBe('/api/option/object_storage/test')
  expect(verify).not.toHaveBeenCalled()
  verify.mockResolvedValueOnce({ proof_token: 'verified' })
  await user.click(screen.getAllByRole('button', { name: 'Activate' })[1])
  await user.click(screen.getByRole('button', { name: 'Continue' }))
  await waitFor(() => expect(post).toHaveBeenCalledTimes(2))
  expect(post.mock.calls[1][0]).toBe('/api/option/object_storage/activate')
  expect(post.mock.calls[1][2]?.headers?.['X-Security-Proof']).toBe('verified')
})

it('opens the key-pair editor directly in the scrollable settings page', async () => {
  const user = userEvent.setup()
  api.defaults.adapter = async (config) => ({
    config,
    status: 200,
    statusText: 'OK',
    headers: {},
    data: {
      success: true,
      data: {
        revision: 0,
        active: '',
        targets: [],
        drivers: [
          {
            id: 'aws-s3',
            label: 'AWS S3',
            credential_modes: ['role', 'static'],
            supports_path_style: true,
          },
        ],
      },
    },
  })
  render(
    <QueryClientProvider
      client={
        new QueryClient({ defaultOptions: { queries: { retry: false } } })
      }
    >
      <SectionPageLayout>
        <SectionPageLayout.Title>Object storage</SectionPageLayout.Title>
        <SectionPageLayout.Content>
          <ObjectStorageSection />
        </SectionPageLayout.Content>
      </SectionPageLayout>
    </QueryClientProvider>,
    { reactStrictMode: true }
  )
  await user.click(
    await screen.findByRole('button', { name: 'Add storage target' })
  )
  await user.selectOptions(screen.getByLabelText('Credentials'), 'static')
  expect(screen.getAllByText('Object storage')).toHaveLength(1)
  for (const element of [
    screen.getByLabelText('Secret Key'),
    screen.getByRole('button', { name: 'Save' }),
  ]) {
    expect(element.closest('[data-slot="card"]')).toBeNull()
    expect(element.closest('.overflow-auto')).toBeInTheDocument()
  }
})
