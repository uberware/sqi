// SPDX-License-Identifier: AGPL-3.0-or-later

// Finds a LabelChip by what a screen reader hears from it: the visually hidden
// "Label: " prefix, the name and, when there is one, the description
// ("Label: urgent (Due Friday)"). Pass it to the *ByText queries:
// `screen.getByText(labelChip('Label: urgent'))`.

import type { MatcherFunction } from '@testing-library/react'

export function labelChip(text: string | RegExp): MatcherFunction {
  return (_content, element) => {
    const prefix = element?.firstElementChild
    if (
      !element ||
      !prefix?.classList.contains('visuallyHidden') ||
      prefix.textContent !== 'Label: '
    ) {
      return false
    }
    const heard = element.textContent ?? ''
    return typeof text === 'string' ? heard === text : text.test(heard)
  }
}
