// The one RFC 4180 encoder for CSV exports.

/** RFC 4180 requires CRLF. */
const CSV_LINE_ENDING = '\r\n'

const CSV_SPECIAL_CHARS = /[",\r\n]/

/**
 * Security: a spreadsheet runs a cell that starts with one of these as a formula (OWASP CSV injection).
 * Model ids come partly from upstreams.
 */
const CSV_FORMULA_LEAD_CHARS = /^[=+\-@\t\r]/

/**
 * A formula-leading value gets a `'` prefix first, then normal RFC 4180 quoting. null and undefined
 * become ''.
 */
function csvField(value: unknown): string {
  let s = value === null || value === undefined ? '' : String(value)
  if (typeof value !== 'number' && CSV_FORMULA_LEAD_CHARS.test(s)) s = `'${s}`
  if (!CSV_SPECIAL_CHARS.test(s)) return s
  return `"${s.replace(/"/g, '""')}"`
}

/** Header plus rows as one CSV string, with CRLF after every row including the last. */
export function toCsv(headers: string[], rows: unknown[][]): string {
  const lines = [headers, ...rows].map((row) => row.map(csvField).join(','))
  return lines.join(CSV_LINE_ENDING) + CSV_LINE_ENDING
}
