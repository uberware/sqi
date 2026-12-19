// SPDX-License-Identifier: AGPL-3.0-or-later

import type { Worker } from '@/api/types'

/**
 * The EXPR fields of a worker that reported no EXPR limits and no extensions:
 * the worker defaults, as the server fills them in. Spread into a test
 * worker fixture.
 */
export const WORKER_EXPR_DEFAULTS: Pick<
  Worker,
  'expr_limits' | 'expr_limits_reported' | 'extensions'
> = {
  expr_limits: {
    operation_limit: 1000000,
    memory_limit: 20000000,
    assignment_positions: 10000,
    assignment_retained_bytes: 20000000,
    let_retained_bytes: 10000000,
  },
  expr_limits_reported: false,
  extensions: [],
}
