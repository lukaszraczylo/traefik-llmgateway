import { useAuthStore } from '@/stores/auth'

/** Upper bound on one admin request; a hung socket would otherwise pin a store's in-flight guard and freeze polling. */
const ADMIN_FETCH_TIMEOUT_MS = 15_000

/** Concurrent GETs for the same key and path share one request (spend.ts asks twice for the default metric). */
const inFlight = new Map<string, Promise<unknown>>()

/** Carries the HTTP status so callers can tell an auth failure from other errors. */
export class AdminApiError extends Error {
  readonly status: number

  constructor(message: string, status: number) {
    super(message)
    this.name = 'AdminApiError'
    this.status = status
  }
}

/**
 * Reads the message of the server's error envelope {"error":{"message"}}, else returns path and status.
 * Never throws on a malformed body.
 */
async function serverErrorMessage(resp: Response, path: string): Promise<string> {
  const fallback = `${path}: HTTP ${resp.status}`
  try {
    const body = (await resp.json()) as { error?: { message?: string } }
    return body.error?.message || fallback
  } catch {
    return fallback
  }
}

/**
 * GETs an /admin/api/* route with the stored key as `x-api-key`. A 401 or 403 rejects the stored key and
 * throws AdminApiError.
 */
export function adminFetch<T>(path: string): Promise<T> {
  const key = useAuthStore().apiKey
  const flightKey = `${key}\0${path}`
  const existing = inFlight.get(flightKey)
  if (existing) return existing as Promise<T>
  const request = doAdminFetch<T>(path, key).finally(() => inFlight.delete(flightKey))
  inFlight.set(flightKey, request)
  return request
}

async function doAdminFetch<T>(path: string, key: string): Promise<T> {
  const auth = useAuthStore()
  const headers: HeadersInit = key ? { 'x-api-key': key } : {}

  let resp: Response
  try {
    resp = await fetch(path, { credentials: 'same-origin', headers, signal: AbortSignal.timeout(ADMIN_FETCH_TIMEOUT_MS) })
  } catch (err) {
    if (err instanceof DOMException && err.name === 'TimeoutError') {
      throw new AdminApiError(`${path}: no response after ${ADMIN_FETCH_TIMEOUT_MS / 1000}s`, 0)
    }
    throw err
  }

  if (!resp.ok) {
    const message = await serverErrorMessage(resp, path)
    if (resp.status === 401 || resp.status === 403) {
      // Late-401 guard: only reject the key that is STILL the one stored —
      // see authStore.reject's own doc comment for why.
      if (auth.apiKey === key) {
        auth.reject('invalid key, or not an admin')
      }
    }
    throw new AdminApiError(message, resp.status)
  }
  try {
    return (await resp.json()) as T
  } catch {
    throw new AdminApiError(`${path}: response was not valid JSON`, resp.status)
  }
}

/** The message of a caught value of unknown type. */
export function messageOf(err: unknown): string {
  return err instanceof Error ? err.message : String(err)
}

/**
 * True for a 401/403: adminFetch already rejected the key, so the caller returns without setting its own
 * error.
 */
export function isAuthRejection(err: unknown): boolean {
  return err instanceof AdminApiError && (err.status === 401 || err.status === 403)
}
