// SPDX-License-Identifier: AGPL-3.0-or-later

import { useQueryClient } from '@tanstack/react-query'
import { queryKeys, useListFarms } from '@/api/queries'
import ErrorBanner from '@/components/ErrorBanner'
import { isWorkerEvent } from '@/ws/events'
import { useWebSocket } from '@/ws/context'

/**
 * One alert per farm whose workers are failing across the board, with the
 * reason the server gives. Renders nothing while no farm has one. The alert
 * is raised and cleared alongside worker events, so those refresh it.
 */
export default function FarmAlertBanner() {
  const queryClient = useQueryClient()
  const { data } = useListFarms()

  useWebSocket('workers', (payload) => {
    if (!isWorkerEvent(payload)) return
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
