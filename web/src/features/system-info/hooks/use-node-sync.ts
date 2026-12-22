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
import { useQuery } from '@tanstack/react-query'

import { canAutoRefetch } from '@/lib/query-client'
import { ROLE } from '@/lib/roles'
import { getRateLimitDelay } from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import { getNodeSync } from '../api'
import {
  NODE_SYNC_QUERY_KEY,
  nodeSyncState,
  registeredSyncTopics,
} from '../lib/node-sync'

const UPDATING_INTERVAL_MS = 3_000
const UPDATING_WINDOW_MS = 30_000
const IDLE_INTERVAL_MS = 30_000

/**
 * Poll quickly only for recent changes. A hidden page indicator checks again
 * on focus or save. The system instances panel watches all topics.
 */
export function useNodeSync(topics?: string[]) {
  const isRoot = useAuthStore(
    (state) => state.auth.user?.role === ROLE.SUPER_ADMIN
  )
  return useQuery({
    queryKey: NODE_SYNC_QUERY_KEY,
    queryFn: getNodeSync,
    enabled: isRoot,
    retry: false,
    meta: { errorToast: false },
    refetchOnWindowFocus: canAutoRefetch,
    refetchInterval: (query) => {
      const { data: sync, error, errorUpdatedAt } = query.state
      if (error) {
        // A short Retry-After must not make a failed poll run more often.
        return Math.max(
          IDLE_INTERVAL_MS,
          getRateLimitDelay(error, errorUpdatedAt)
        )
      }
      if (!sync) return IDLE_INTERVAL_MS
      const watched = registeredSyncTopics(sync, topics)
      const online = sync.nodes.filter((node) => node.online)
      if (topics && (online.length < 2 || watched.length === 0)) return false
      const now = Date.now()
      const updating = sync.topics.some(
        ({ topic, updated_at }) =>
          watched.includes(topic) &&
          Math.abs(now - updated_at * 1000) < UPDATING_WINDOW_MS &&
          online.some((node) => nodeSyncState(node, [topic]) === 'updating')
      )
      return updating ? UPDATING_INTERVAL_MS : IDLE_INTERVAL_MS
    },
  })
}
