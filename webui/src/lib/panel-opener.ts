// The element that opened a panel. It is read at open time, because the panel can mount after it lost focus.
let opener: HTMLElement | null = null

export function rememberOpener(): void {
  opener = typeof document !== 'undefined' && document.activeElement instanceof HTMLElement ? document.activeElement : null
}

/** Focuses the opener again, unless something else already holds the focus. */
export function restoreOpenerFocus(): void {
  if (document.activeElement !== document.body || !opener) return
  if (opener.isConnected) return opener.focus()
  // The page renders again while the panel is open, so the opener can be a new element with the same label.
  const label = opener.textContent?.trim()
  if (!label) return
  const twin = [...document.querySelectorAll<HTMLElement>(opener.tagName)].find((el) => el.textContent?.trim() === label)
  twin?.focus()
}
