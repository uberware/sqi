// SPDX-License-Identifier: AGPL-3.0-or-later
/* eslint-disable react-refresh/only-export-components -- context files export both provider and hooks */

import { createContext, useContext, useEffect, useLayoutEffect, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { invalidateLabelled, queryKeys } from '@/api/queries'
import { WebSocketClient } from './client'
import { isJobEvent, isLabelsEvent } from './events'
import type { ConnectionState, MessageHandler } from './types'

export type { ConnectionState, MessageHandler }

function buildWsUrl(): string {
  const { protocol, host } = window.location
  const wsProtocol = protocol === 'https:' ? 'wss:' : 'ws:'
  return `${wsProtocol}//${host}/api/v1/ws`
}

/**
 * How long the provider waits after an `overflow` before refetching, so the
 * overflows of one drained send queue (one per subject) cost one refetch.
 */
export const OVERFLOW_REFRESH_DELAY_MS = 100

interface WsContextValue {
  client: WebSocketClient
  state: ConnectionState
}

const WsContext = createContext<WsContextValue | null>(null)

function useWsContext(): WsContextValue {
  const ctx = useContext(WsContext)
  if (!ctx) throw new Error('WebSocket hooks must be used inside WebSocketProvider')
  return ctx
}

/**
 * Provides a single {@link WebSocketClient} to the React tree and tracks its
 * connection state. Connects on mount and disconnects on unmount. Live queries
 * are refetched after a reconnect and after an `overflow`, since pushes missed
 * then are not replayed. A labels push on `jobs` (while any view subscribes to
 * it) refetches the labels, jobs and products, once per push.
 *
 * @param url - Optional explicit WebSocket URL; defaults to `/api/v1/ws` on the
 *   current origin (with `ws`/`wss` chosen from the page protocol).
 */
export function WebSocketProvider({ children, url }: { children: ReactNode; url?: string }) {
  // useState lazy init creates the client exactly once per mount — stable across renders.
  const [client] = useState(() => new WebSocketClient(url ?? buildWsUrl()))
  const [state, setState] = useState<ConnectionState>('disconnected')
  const queryClient = useQueryClient()

  useEffect(() => {
    // After a drop the socket may have landed on a different server (a
    // failover), whose event stream this browser has never seen: pushes missed
    // in between are never replayed, so refetch whatever is on screen.
    let dropped = false
    const off = client.onStateChange((next) => {
      if (next === 'reconnecting') dropped = true
      if (next === 'connected' && dropped) {
        dropped = false
        void queryClient.invalidateQueries()
      }
      setState(next)
    })
    // An overflow means the server dropped pushes for a subject. Which queries
    // a subject feeds is known only to the views, so refetch everything on
    // screen, as after a reconnect, once per burst.
    let overflowTimer: ReturnType<typeof setTimeout> | null = null
    const offOverflow = client.onOverflow(() => {
      if (overflowTimer !== null) return
      overflowTimer = setTimeout(() => {
        overflowTimer = null
        void queryClient.invalidateQueries()
      }, OVERFLOW_REFRESH_DELAY_MS)
    })
    // Label changes reach every `jobs` subscriber; handle them here, once, not
    // in each view. A labels push names no job, so the views' guards skip it.
    const offPush = client.onPush((subject, payload) => {
      if (subject !== 'jobs') return
      if (isLabelsEvent(payload)) {
        invalidateLabelled(queryClient)
      } else if (isJobEvent(payload) && payload.change === 'labels') {
        // The job's own views refetch it; the label usage counts moved too.
        void queryClient.invalidateQueries({ queryKey: queryKeys.labels.all })
      }
    })
    client.connect()
    return () => {
      off()
      offOverflow()
      offPush()
      if (overflowTimer !== null) clearTimeout(overflowTimer)
      client.disconnect()
    }
  }, [client, queryClient])

  return <WsContext.Provider value={{ client, state }}>{children}</WsContext.Provider>
}

/**
 * Subscribe to push messages for `subject` for the lifetime of the calling
 * component. Unsubscribes automatically on unmount or when `subject` changes.
 * The handler reference is stabilised internally, so callers may pass an inline
 * arrow function without causing re-subscription on every render.
 *
 * @param subject - Subject to subscribe to (e.g. `jobs`, `workers`).
 * @param handler - Invoked with the payload and full envelope of each push.
 */
export function useWebSocket(subject: string, handler: MessageHandler): void {
  const { client } = useWsContext()
  const handlerRef = useRef<MessageHandler>(handler)
  useLayoutEffect(() => {
    handlerRef.current = handler
  })

  useEffect(() => {
    const stableHandler: MessageHandler = (payload, envelope) => {
      handlerRef.current(payload, envelope)
    }
    client.subscribe(subject, stableHandler)
    return () => {
      client.unsubscribe(subject, stableHandler)
    }
  }, [client, subject])
}

/** Subscribes to nothing in particular: the provider handles the pushes. */
const ignorePush: MessageHandler = () => {}

/**
 * Keep the labels, and the jobs and products that show them, live while the
 * calling component is mounted. The provider refetches them on a labels push,
 * which arrives on `jobs` only while something subscribes to that subject, so
 * a view that shows labels but no job list subscribes here.
 */
export function useLabelsLive(): void {
  useWebSocket('jobs', ignorePush)
}

/**
 * Call `onMissed` whenever pushes for `subject` may have been missed: the
 * server sent an `overflow` for it, or the socket reconnected after a drop.
 * The provider already refetches the query cache then; a component that
 * appends pushes to state of its own uses this to catch up over REST.
 *
 * @param subject - Subject whose pushes the component keeps (e.g. `tasks/{id}/logs`).
 * @param onMissed - Invoked once per overflow or reconnect; stabilised like
 *   {@link useWebSocket}'s handler.
 */
export function useMissedPushes(subject: string, onMissed: () => void): void {
  const { client } = useWsContext()
  const onMissedRef = useRef(onMissed)
  useLayoutEffect(() => {
    onMissedRef.current = onMissed
  })

  useEffect(() => {
    let dropped = false
    const offState = client.onStateChange((next) => {
      if (next === 'reconnecting') dropped = true
      if (next === 'connected' && dropped) {
        dropped = false
        onMissedRef.current()
      }
    })
    const offOverflow = client.onOverflow((overflowed) => {
      if (overflowed === subject) onMissedRef.current()
    })
    return () => {
      offState()
      offOverflow()
    }
  }, [client, subject])
}

/** Read the current WebSocket {@link ConnectionState} from context. */
export function useConnectionState(): ConnectionState {
  return useWsContext().state
}
