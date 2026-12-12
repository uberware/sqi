// SPDX-License-Identifier: AGPL-3.0-or-later

import { useQueryClient } from '@tanstack/react-query'
import { queryKeys, useListFarms } from '@/api/queries'
import ErrorBanner from '@/components/ErrorBanner'
import { isFarmAlertEvent } from '@/ws/events'
import { useWebSocket } from '@/ws/context'

/**
 * One alert per farm whose workers are failing across the board, with the
 * reason the server gives. Renders nothing while no farm has one. The server
 * pushes a farm alert event on the workers subject when an alert is raised
 * or cleared, and the farms are refetched at once. A push the server dropped
 * is followed by an overflow, after which the WebSocket provider refetches
 * every live query, this one included; the slow poll covers anything else.
 */
const FARM_ALERT_REFETCH_MS = 300_000

export default function FarmAlertBanner() {
  const queryClient = useQueryClient()
  const { data } = useListFarms({ refetchInterval: FARM_ALERT_REFETCH_MS })

  useWebSocket('workers', (payload) => {
    if (!isFarmAlertEvent(payload)) return
    void queryClient.invalidateQueries({ queryKey: queryKeys.farms.all })
  })

  const farms = Array.isArray(data) ? data : []
  const alerting = farms.filter((f) => f.failure_alert_reason)
  return (
    <>
      {alerting.map((f) => (
        <ErrorBanner key={f.id} variant="warning">
          <span>
            {farms.length > 1 ? `${f.name}: ` : ''}
            {f.failure_alert_reason}
          </span>
        </ErrorBanner>
      ))}
    </>
  )
}
