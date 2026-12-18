// SPDX-License-Identifier: AGPL-3.0-or-later

import type { AckPayload, ConnectionState, Envelope, MessageHandler } from './types'

export type { ConnectionState, Envelope, MessageHandler }

const BASE_DELAY_MS = 1_000
const MAX_DELAY_MS = 30_000
const MAX_ATTEMPTS = 10

function isEnvelope(v: unknown): v is Envelope {
  if (typeof v !== 'object' || v === null) return false
  const obj = v as Record<string, unknown>
  return typeof obj['type'] === 'string' && typeof obj['seq'] === 'number'
}

/**
 * Manages a persistent WebSocket connection to `/api/v1/ws`.
 *
 * Reconnects automatically with exponential backoff (capped at
 * {@link MAX_DELAY_MS}, giving up after {@link MAX_ATTEMPTS}), re-subscribes all
 * active subjects on reconnect, and dispatches incoming `push` messages to the
 * handlers registered for their subject. An `overflow` message (the server
 * dropped pushes for a subject because this connection fell behind) goes to
 * the {@link onOverflow} listeners instead. Malformed frames are logged and
 * discarded rather than thrown.
 */
export class WebSocketClient {
  private readonly url: string
  private ws: WebSocket | null = null
  private state: ConnectionState = 'disconnected'
  private stateListeners = new Set<(state: ConnectionState) => void>()
  private overflowListeners = new Set<(subject: string) => void>()
  private handlers = new Map<string, Set<MessageHandler>>()
  /** Subjects subscribed with `live`, which replay nothing on (re)subscribe. */
  private liveSubjects = new Set<string>()
  private seq = 0
  /** Subject of each subscribe awaiting its ack, by the seq it was sent with. */
  private pendingSubscribes = new Map<number, string>()
  private reconnectAttempt = 0
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null
  private stopped = false

  /** @param url - Absolute WebSocket URL to connect to, e.g. `wss://host/api/v1/ws`. */
  constructor(url: string) {
    this.url = url
  }

  /** Open the connection (or reconnect from scratch), resetting backoff state. */
  connect(): void {
    this.stopped = false
    this.reconnectAttempt = 0
    this._clearTimer()
    if (this.ws !== null) {
      this.ws.onclose = null
      this.ws.close()
    }
    this._openSocket()
  }

  /** Close the connection and stop reconnecting until {@link connect} is called again. */
  disconnect(): void {
    this.stopped = true
    this._clearTimer()
    if (this.ws !== null) {
      this.ws.onclose = null
      this.ws.close()
      this.ws = null
    }
    this._setState('disconnected')
  }

  /**
   * Register `handler` for pushes on `subject`. The first handler for a subject
   * sends a `subscribe` frame to the server; later handlers attach locally, and
   * their `options` are ignored.
   *
   * @param options.live - Subscribe without replaying the subject's buffered
   *   pushes, on this connection and every reconnect. For a subscriber that
   *   refetches what it needs on connect anyway, so a replayed push would only
   *   repeat that refetch.
   */
  subscribe(subject: string, handler: MessageHandler, options: { live?: boolean } = {}): void {
    let set = this.handlers.get(subject)
    if (!set) {
      set = new Set()
      this.handlers.set(subject, set)
      if (options.live) this.liveSubjects.add(subject)
      this._sendSubscribe(subject)
    }
    set.add(handler)
  }

  /**
   * Remove a previously registered `handler`. When the last handler for a
   * subject is removed, an `unsubscribe` frame is sent to the server.
   */
  unsubscribe(subject: string, handler: MessageHandler): void {
    const set = this.handlers.get(subject)
    if (!set) return
    set.delete(handler)
    if (set.size === 0) {
      this.handlers.delete(subject)
      this.liveSubjects.delete(subject)
      this._sendUnsubscribe(subject)
    }
  }

  /** Return the current connection state. */
  getState(): ConnectionState {
    return this.state
  }

  /**
   * Subscribe to connection-state changes.
   * @returns An unsubscribe function that detaches the listener.
   */
  onStateChange(listener: (state: ConnectionState) => void): () => void {
    this.stateListeners.add(listener)
    return () => {
      this.stateListeners.delete(listener)
    }
  }

  /**
   * Listen for `overflow` messages: the server dropped at least one push for
   * the subject, so state built from its pushes may be stale and should be
   * read again over REST.
   * @returns An unsubscribe function that detaches the listener.
   */
  onOverflow(listener: (subject: string) => void): () => void {
    this.overflowListeners.add(listener)
    return () => {
      this.overflowListeners.delete(listener)
    }
  }

  private _openSocket(): void {
    this._setState('connecting')
    const ws = new WebSocket(this.url)
    this.ws = ws
    // Acks for the previous connection's subscribes will never arrive.
    this.pendingSubscribes.clear()

    ws.onopen = () => {
      this.reconnectAttempt = 0
      this._setState('connected')
      for (const subject of this.handlers.keys()) {
        this._sendSubscribe(subject)
      }
    }

    ws.onmessage = (event: MessageEvent) => {
      this._handleMessage(event.data as string)
    }

    // onerror is always followed by onclose; let onclose drive the reconnect.
    ws.onerror = () => {}

    ws.onclose = () => {
      if (this.stopped) return
      this._scheduleReconnect()
    }
  }

  private _scheduleReconnect(): void {
    if (this.reconnectAttempt >= MAX_ATTEMPTS) {
      this._setState('failed')
      return
    }
    this._setState('reconnecting')
    const delay = Math.min(BASE_DELAY_MS * 2 ** this.reconnectAttempt, MAX_DELAY_MS)
    this.reconnectAttempt++
    this.reconnectTimer = setTimeout(() => {
      this._openSocket()
    }, delay)
  }

  private _clearTimer(): void {
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer)
      this.reconnectTimer = null
    }
  }

  private _handleMessage(raw: string): void {
    let parsed: unknown
    try {
      parsed = JSON.parse(raw)
    } catch {
      console.error('[sqi/ws] failed to parse message:', raw)
      return
    }
    if (!isEnvelope(parsed)) {
      console.error('[sqi/ws] invalid envelope shape:', raw)
      return
    }
    if (parsed.type === 'error') {
      console.error('[sqi/ws] server error:', parsed.payload)
      return
    }
    if (parsed.type === 'ack') {
      this._handleAck(parsed.payload)
      return
    }
    if (parsed.type === 'overflow') {
      const { subject } = parsed
      if (subject) this.overflowListeners.forEach((l) => l(subject))
      return
    }
    if (parsed.type !== 'push' || !parsed.subject) return
    const handlers = this.handlers.get(parsed.subject)
    handlers?.forEach((h) => h(parsed.payload, parsed))
  }

  /**
   * Warns when the server refuses a subscribe (e.g. past the server's
   * `http.websocket.max_subscriptions`), naming the subject, which otherwise
   * just never receives a push.
   */
  private _handleAck(payload: unknown): void {
    if (typeof payload !== 'object' || payload === null) return
    const { client_seq: clientSeq, error } = payload as Partial<Record<keyof AckPayload, unknown>>
    if (typeof clientSeq !== 'number') return
    const subject = this.pendingSubscribes.get(clientSeq)
    this.pendingSubscribes.delete(clientSeq)
    if (subject !== undefined && typeof error === 'string' && error !== '') {
      console.warn(`[sqi/ws] subscription to ${subject} refused:`, error)
    }
  }

  private _send(msg: object): void {
    if (this.ws?.readyState === WebSocket.OPEN) {
      this.ws.send(JSON.stringify(msg))
    }
  }

  private _sendSubscribe(subject: string): void {
    const seq = ++this.seq
    if (this.ws?.readyState === WebSocket.OPEN) this.pendingSubscribes.set(seq, subject)
    const payload = this.liveSubjects.has(subject) ? { live: true } : { since_seq: 0 }
    this._send({ type: 'subscribe', subject, seq, payload })
  }

  private _sendUnsubscribe(subject: string): void {
    this._send({ type: 'unsubscribe', subject, seq: ++this.seq })
  }

  private _setState(state: ConnectionState): void {
    if (this.state === state) return
    this.state = state
    this.stateListeners.forEach((l) => l(state))
  }
}
