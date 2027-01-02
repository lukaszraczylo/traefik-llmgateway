// The element that opened a panel. It is read at open time, because the panel can mount after it lost focus.
let opener: HTMLElement | null = null

export function rememberOpener(): void {
  opener = typeof document !== 'undefined' && document.activeElement instanceof HTMLElement ? document.activeElement : null
}

/** Focuses the opener again, unless something else already holds the focus. */
export function restoreOpenerFocus(): void {
  // Used once, so that a panel opened some other way never jumps to an old opener.
  const from = opener
  opener = null
  if (document.activeElement !== document.body || !from) return
  if (from.isConnected) return from.focus()
  // The page renders again while the panel is open, so the opener can be a new element with the same label.
  const label = from.textContent?.trim()
  if (!label) return
  const twin = [...document.querySelectorAll<HTMLElement>(from.tagName)].find((el) => el.textContent?.trim() === label)
  twin?.focus()
}
