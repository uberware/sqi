// SPDX-License-Identifier: AGPL-3.0-or-later

package presetlib

import "time"

// SetRetryDelay sets the wait before s's first retry, so tests need not wait
// the production delay.
func (s *Service) SetRetryDelay(d time.Duration) { s.retryDelay = d }

// SetClientTimeout sets the HTTP client's per-request timeout.
func (s *Service) SetClientTimeout(d time.Duration) { s.client.Timeout = d }
