import { copyText } from '@/lib/clipboard'

/** utf-8 charset so a spreadsheet reads non-ASCII text correctly. */
export const CSV_MIME_TYPE = 'text/csv;charset=utf-8;'

/** 'downloaded', or the clipboard fallback's outcome. */
export type DownloadOutcome = 'downloaded' | 'copied' | 'selected' | 'failed'

/**
 * Delay before revokeObjectURL: revoking right after click() can cancel the download in WebKit and old
 * Firefox.
 */
const REVOKE_DELAY_MS = 1000

/**
 * Saves `content` as a file through a Blob and `<a download>`. Falls back to copyText only when that
 * machinery is missing or throws; a silently blocked download is not detected.
 */
export async function downloadText(filename: string, content: string, mimeType = CSV_MIME_TYPE): Promise<DownloadOutcome> {
  if (typeof document === 'undefined') return 'failed'
  try {
    const blob = new Blob([content], { type: mimeType })
    const url = URL.createObjectURL(blob)
    const anchor = document.createElement('a')
    anchor.href = url
    anchor.download = filename
    document.body.appendChild(anchor)
    anchor.click()
    anchor.remove()
    setTimeout(() => URL.revokeObjectURL(url), REVOKE_DELAY_MS)
    return 'downloaded'
  } catch {
    return copyText(content)
  }
}
