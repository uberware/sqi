// SPDX-License-Identifier: AGPL-3.0-or-later

import type { PresetListItem } from '@/api/types'

const STATUS_LABEL: Record<string, string> = {
  not_installed: 'Not installed',
  installed: 'Installed',
  update_available: 'Update available',
}

/** The words shown for a preset's status, on the list and the detail page. */
export function presetStatusLabel(preset: PresetListItem): string {
  if (preset.status === 'requires_newer') {
    return `Needs sqi ${preset.min_sqi_version ?? ''} or later`
  }
  return STATUS_LABEL[preset.status] ?? preset.status
}
