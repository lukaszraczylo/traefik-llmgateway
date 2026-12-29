/**
 * Copies with the Clipboard API (secure contexts only). On failure it selects `sourceEl` so the user can
 * copy by hand, and returns which of the two happened.
 */
export async function copyText(text: string, sourceEl?: HTMLElement): Promise<'copied' | 'selected' | 'failed'> {
  if (navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text)
      return 'copied'
    } catch {
      // Fall through to the selection fallback below.
    }
  }
  if (!sourceEl) return 'failed'
  const range = document.createRange()
  range.selectNodeContents(sourceEl)
  const selection = window.getSelection()
  if (!selection) return 'failed'
  selection.removeAllRanges()
  selection.addRange(range)
  return 'selected'
}
