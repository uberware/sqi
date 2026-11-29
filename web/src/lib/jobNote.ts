// SPDX-License-Identifier: AGPL-3.0-or-later

/** The server's limit on a job note, in characters (code points) after normalization. */
export const JOB_NOTE_MAX = 1000

/**
 * The note the server stores for `text`: CRLF and lone CR turned into LF, and
 * surrounding whitespace trimmed. An empty result means no note.
 */
export function normalizeJobNote(text: string): string {
  return text.replace(/\r\n?/g, '\n').trim()
}

/**
 * Length of `text` as the server counts it: code points of the normalized
 * note, not UTF-16 units, so an emoji counts once and the counter agrees with
 * the server's 400 right at {@link JOB_NOTE_MAX}.
 */
export function jobNoteLength(text: string): number {
  return Array.from(normalizeJobNote(text)).length
}

/** The note's first line, which the job list shows under the job name. */
export function jobNoteFirstLine(note: string): string {
  const end = note.indexOf('\n')
  return end === -1 ? note : note.slice(0, end)
}
