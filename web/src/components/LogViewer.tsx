// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState, memo, useLayoutEffect } from 'react'
import AnsiToHtml from 'ansi-to-html'
import { Check } from '@/components/icons'
import { fetchTaskLogs } from '@/api/queries'
import { useMissedPushes, useWebSocket } from '@/ws/context'
import type { TaskLog, TaskStatus } from '@/api/types'
import styles from './LogViewer.module.css'

// ── ANSI converter ────────────────────────────────────────────────────────

const ansiConverter = new AnsiToHtml({ escapeXML: true, stream: false })

function toHtmlSafe(raw: string): string {
  try {
    return ansiConverter.toHtml(raw)
  } catch {
    return raw.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
  }
}

function stripAnsi(str: string): string {
  // eslint-disable-next-line no-control-regex -- intentional ANSI strip
  return str.replace(/\x1b\[[0-9;]*[a-zA-Z]/g, '')
}

// ── Internal line representation ──────────────────────────────────────────

interface LogLine {
  key: string
  lineNumber: number
  stream: 'stdout' | 'stderr'
  html: string
  plain: string
}

function chunkToLines(chunk: TaskLog, baseLineNumber: number): LogLine[] {
  const rawLines = chunk.data.split('\n')
  const trimmed =
    rawLines.length > 1 && rawLines[rawLines.length - 1] === '' ? rawLines.slice(0, -1) : rawLines

  return trimmed.map((raw, i) => ({
    key: `${chunk.id}:${i}`,
    lineNumber: baseLineNumber + i,
    stream: chunk.stream,
    html: toHtmlSafe(raw),
    plain: stripAnsi(raw),
  }))
}

function chunksToLines(chunks: TaskLog[]): LogLine[] {
  let lineNumber = 1
  const result: LogLine[] = []
  for (const chunk of chunks) {
    const chunkLines = chunkToLines(chunk, lineNumber)
    for (const l of chunkLines) result.push(l)
    lineNumber += chunkLines.length
  }
  return result
}

// ── LogLineRow ─────────────────────────────────────────────────────────────

interface LogLineRowProps {
  line: LogLine
}

const LogLineRow = memo(function LogLineRow({ line }: LogLineRowProps) {
  return (
    <div
      className={`${styles.logLine} ${line.stream === 'stderr' ? styles.streamStderr : styles.streamStdout}`}
    >
      <span className={styles.gutter}>{line.lineNumber}</span>
      <span
        className={styles.logText}
        // Content comes from the server's log store (trusted), converted by ansi-to-html
        // which emits only <span style="color:..."> wrappers — XSS surface is minimal.
        dangerouslySetInnerHTML={{ __html: line.html }}
      />
    </div>
  )
})

// ── WebSocket log push type (matches ws.TaskLogPush on the server) ─────────

interface TaskLogPush {
  task_id: string
  attempt_id?: string
  seq_num: number
  stream: string
  data: string
  at: string
}

// ── Stored and live chunks ─────────────────────────────────────────────────

/** A chunk's identity in REST pages and pushes alike; a retry restarts `seq_num`. */
function chunkKey(chunk: Pick<TaskLog, 'attempt_id' | 'seq_num'>): string {
  return `${chunk.attempt_id}:${chunk.seq_num}`
}

interface LogState {
  /** Chunks read over REST, in the server's order. */
  stored: TaskLog[]
  /** Pushed chunks no REST page has returned yet, in arrival order, shown after `stored`. */
  live: TaskLog[]
  /** Rendered lines added while auto-scroll was paused (lines, not pushes). */
  unread: number
}

const emptyLog: LogState = { stored: [], live: [], unread: 0 }

function lineCount(chunks: TaskLog[]): number {
  return chunks.reduce((n, chunk) => n + chunkToLines(chunk, 0).length, 0)
}

/**
 * Appends REST chunks not yet stored and retires the live copies they replace,
 * so a chunk whose push was dropped takes its place in the server's order.
 * With `countUnread`, lines that were not on screen before count as unread.
 */
function addStored(log: LogState, items: TaskLog[], countUnread: boolean): LogState {
  const stored = new Set(log.stored.map(chunkKey))
  const fresh = items.filter((chunk) => !stored.has(chunkKey(chunk)))
  if (fresh.length === 0) return log
  const freshKeys = new Set(fresh.map(chunkKey))
  const shown = new Set(log.live.map(chunkKey))
  const unseen = fresh.filter((chunk) => !shown.has(chunkKey(chunk)))
  return {
    stored: [...log.stored, ...fresh],
    live: log.live.filter((chunk) => !freshKeys.has(chunkKey(chunk))),
    unread: log.unread + (countUnread ? lineCount(unseen) : 0),
  }
}

function clearUnread(log: LogState): LogState {
  return log.unread === 0 ? log : { ...log, unread: 0 }
}

/** The stream sequence of the last chunk of a REST page, or `cursor` for an empty page. */
function lastNatsSeq(items: TaskLog[], cursor: number): number {
  return items[items.length - 1]?.nats_seq ?? cursor
}

/** Appends a pushed chunk unless it is already shown. */
function addLive(log: LogState, chunk: TaskLog, countUnread: boolean): LogState {
  const key = chunkKey(chunk)
  if (log.stored.some((c) => chunkKey(c) === key) || log.live.some((c) => chunkKey(c) === key)) {
    return log
  }
  return {
    ...log,
    live: [...log.live, chunk],
    unread: log.unread + (countUnread ? lineCount([chunk]) : 0),
  }
}

// ── LogViewer ──────────────────────────────────────────────────────────────

const INITIAL_LIMIT = 500

export interface LogViewerProps {
  taskId: string
  taskStatus: TaskStatus
}

export default function LogViewer({ taskId, taskStatus }: LogViewerProps) {
  const isLive = taskStatus === 'running' || taskStatus === 'assigned'

  // ── Auto-scroll state — declared first so WS handler can reference ────────

  const [autoScroll, setAutoScroll] = useState(true)

  // ── Chunks ────────────────────────────────────────────────────────────────

  const [log, setLog] = useState<LogState>(emptyLog)
  const [hasMore, setHasMore] = useState(false)
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState<string | null>(null)
  const [loadingMore, setLoadingMore] = useState(false)
  const unreadCount = log.unread

  // The stream sequence of the last stored chunk: the next REST page starts after it.
  const cursorRef = useRef(0)
  // One REST read past the cursor at a time ("Load more" or a catch-up).
  const fetchingRef = useRef(false)
  // Pushes were missed while a catch-up was running: run it again.
  const catchUpAgainRef = useRef(false)

  // Initial fetch: runs whenever taskId changes (component is re-keyed by parent).
  useEffect(() => {
    let canceled = false
    cursorRef.current = 0
    fetchTaskLogs({ taskId, afterNatsSeq: 0, limit: INITIAL_LIMIT })
      .then((resp) => {
        if (canceled) return
        // Keep chunks pushed while the page was in flight that it does not hold.
        setLog((prev) => addStored({ ...emptyLog, live: prev.live }, resp.items, false))
        cursorRef.current = lastNatsSeq(resp.items, 0)
        setHasMore(resp.items.length >= INITIAL_LIMIT)
        setLoading(false)
      })
      .catch((err: unknown) => {
        if (canceled) return
        setLoadError(err instanceof Error ? err.message : 'Failed to load logs')
        setLoading(false)
      })
    return () => {
      canceled = true
    }
  }, [taskId])

  async function fetchNextPage(): Promise<TaskLog[]> {
    const resp = await fetchTaskLogs({
      taskId,
      afterNatsSeq: cursorRef.current,
      limit: INITIAL_LIMIT,
    })
    cursorRef.current = lastNatsSeq(resp.items, cursorRef.current)
    return resp.items
  }

  // ── Live log chunks via WebSocket ─────────────────────────────────────────

  // Sync latest autoScroll value into a ref so the WS handler always reads current state.
  const autoScrollRef = useRef(autoScroll)
  useLayoutEffect(() => {
    autoScrollRef.current = autoScroll
  })

  useWebSocket(`tasks/${taskId}/logs`, (payload) => {
    if (!isLive) return
    const push = payload as TaskLogPush
    if (!push || typeof push.data !== 'string') return

    const liveChunk: TaskLog = {
      id: `live-${push.attempt_id ?? ''}-${push.seq_num}`,
      task_id: push.task_id,
      attempt_id: push.attempt_id ?? '',
      seq_num: push.seq_num,
      // A push carries no stream sequence; the chunk is replaced by its stored copy.
      nats_seq: 0,
      stream: push.stream === 'stderr' ? 'stderr' : 'stdout',
      data: push.data,
      at: push.at,
      received_at: push.at,
    }
    setLog((prev) => addLive(prev, liveChunk, !autoScrollRef.current))
  })

  // ── Catch up on missed pushes ─────────────────────────────────────────────

  // The server dropped pushes for this log, or the socket reconnected: read
  // the stored chunks past the cursor. While earlier pages are still unloaded,
  // "Load more" reaches the missed chunks instead.
  useMissedPushes(`tasks/${taskId}/logs`, () => {
    if (!isLive || loading || hasMore) return
    void catchUp()
  })

  async function catchUp() {
    if (fetchingRef.current) {
      catchUpAgainRef.current = true
      return
    }
    fetchingRef.current = true
    try {
      do {
        catchUpAgainRef.current = false
        for (;;) {
          const items = await fetchNextPage()
          setLog((prev) => addStored(prev, items, !autoScrollRef.current))
          if (items.length < INITIAL_LIMIT) break
        }
      } while (catchUpAgainRef.current)
    } catch (err: unknown) {
      setLoadError(err instanceof Error ? err.message : 'Failed to load missed logs')
    } finally {
      fetchingRef.current = false
    }
  }

  // ── Load more pages ───────────────────────────────────────────────────────

  function loadMore() {
    if (loadingMore || !hasMore || fetchingRef.current) return
    fetchingRef.current = true
    setLoadingMore(true)
    fetchNextPage()
      .then((items) => {
        setLog((prev) => addStored(prev, items, false))
        setHasMore(items.length >= INITIAL_LIMIT)
      })
      .catch((err: unknown) => {
        setLoadError(err instanceof Error ? err.message : 'Failed to load more logs')
      })
      .finally(() => {
        fetchingRef.current = false
        setLoadingMore(false)
      })
  }

  // ── Derived log lines ─────────────────────────────────────────────────────

  const lines = chunksToLines([...log.stored, ...log.live])

  // ── Scroll behaviour ──────────────────────────────────────────────────────

  const bodyRef = useRef<HTMLDivElement>(null)
  const bottomRef = useRef<HTMLDivElement>(null)

  // Scroll to bottom on new lines while auto-scroll is active.
  useEffect(() => {
    if (autoScroll && bottomRef.current) {
      bottomRef.current.scrollIntoView({ behavior: 'instant' })
    }
  }, [lines.length, autoScroll])

  function handleScroll() {
    const el = bodyRef.current
    if (!el) return
    const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 40
    if (atBottom && !autoScroll) {
      setAutoScroll(true)
      setLog(clearUnread)
    } else if (!atBottom && autoScroll) {
      setAutoScroll(false)
    }
  }

  function jumpToBottom() {
    setAutoScroll(true)
    setLog(clearUnread)
    bottomRef.current?.scrollIntoView({ behavior: 'smooth' })
  }

  function toggleAutoScroll() {
    if (autoScroll) {
      setAutoScroll(false)
    } else {
      jumpToBottom()
    }
  }

  // ── Copy to clipboard ─────────────────────────────────────────────────────

  const [copied, setCopied] = useState(false)
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)

  useEffect(
    () => () => {
      if (copyTimerRef.current !== null) clearTimeout(copyTimerRef.current)
    },
    [],
  )

  function handleCopy() {
    const text = lines.map((l) => l.plain).join('\n')
    void navigator.clipboard
      .writeText(text)
      .then(() => {
        setCopied(true)
        if (copyTimerRef.current !== null) clearTimeout(copyTimerRef.current)
        copyTimerRef.current = setTimeout(() => setCopied(false), 1500)
      })
      .catch(() => {
        // Clipboard unavailable in some browser contexts; silently ignore.
      })
  }

  // ── Render ────────────────────────────────────────────────────────────────

  return (
    <div className={styles.panel} role="log" aria-label="Task log output">
      {/* Controls bar */}
      <div className={styles.controls}>
        <div className={styles.controlsLeft}>
          {isLive && (
            <span className={styles.liveIndicator} aria-label="Live updates active">
              <span className={styles.liveDot} aria-hidden="true" />
              Live
            </span>
          )}
          {lines.length > 0 && (
            <span className={styles.lineCount}>
              {lines.length} line{lines.length !== 1 ? 's' : ''}
            </span>
          )}
        </div>
        <div className={styles.controlsRight}>
          <button
            className={`${styles.controlBtn} ${autoScroll ? styles.controlBtnActive : styles.controlBtnPrimary}`}
            onClick={toggleAutoScroll}
            type="button"
            aria-pressed={autoScroll}
          >
            {autoScroll ? 'Pause scroll' : 'Resume scroll'}
          </button>
          <button
            className={`${styles.controlBtn} ${styles.controlBtnPrimary}`}
            onClick={handleCopy}
            type="button"
            aria-label="Copy log text to clipboard"
            disabled={lines.length === 0}
          >
            {copied ? (
              <>
                <Check size={13} /> Copied
              </>
            ) : (
              'Copy'
            )}
          </button>
        </div>
      </div>

      {/* Scrollable log body */}
      <div className={styles.body} ref={bodyRef} onScroll={handleScroll} aria-label="Log lines">
        {loading && <div className={styles.empty}>Loading logs…</div>}

        {!loading && loadError !== null && (
          <div className={styles.errorMsg} role="alert">
            {loadError}
          </div>
        )}

        {!loading && loadError === null && lines.length === 0 && (
          <div className={styles.empty}>No log output yet.</div>
        )}

        {lines.map((line) => (
          <LogLineRow key={line.key} line={line} />
        ))}

        {!loading && hasMore && (
          <div className={styles.loadMore}>
            <button
              className={styles.loadMoreBtn}
              onClick={loadMore}
              disabled={loadingMore}
              type="button"
            >
              {loadingMore ? 'Loading…' : 'Load more'}
            </button>
          </div>
        )}

        <div ref={bottomRef} aria-hidden="true" />
      </div>

      {/* Jump-to-bottom bar when paused with unread lines */}
      {!autoScroll && unreadCount > 0 && (
        <div className={styles.jumpBar}>
          <span className={styles.unreadBadge} aria-label={`${unreadCount} unread lines`}>
            {unreadCount} new line{unreadCount !== 1 ? 's' : ''}
          </span>
          <button className={styles.jumpBtn} onClick={jumpToBottom} type="button">
            Jump to bottom
          </button>
        </div>
      )}
    </div>
  )
}
