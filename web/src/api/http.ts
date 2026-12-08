/**
 * Fetch wrapper for Pipewright API.
 *
 * - Reads pipewright_csrf cookie and attaches X-CSRF-Token header on write methods
 *   (POST / PUT / PATCH / DELETE) — "double-submit cookie" CSRF protection.
 * - On 401, redirects to /login (preserving current URL as ?redirect=).
 * - Parses the canonical error envelope { error: { code, message } }.
 */

import { currentLocale } from '../i18n'
import { resetOpsAuth } from '../utils/opsAuth'
import { sessionExpired } from '../utils/sessionExpired'

export interface ApiError {
  code: string
  message: string
}

export class HttpError extends Error {
  constructor(
    public readonly status: number,
    public readonly apiError: ApiError | null,
    message: string,
  ) {
    super(message)
    this.name = 'HttpError'
  }
}

/** Read a cookie value by name. Returns empty string if not found. */
function getCookie(name: string): string {
  const match = document.cookie.split(';').find((c) => c.trim().startsWith(name + '='))
  return match ? decodeURIComponent(match.trim().slice(name.length + 1)) : ''
}

const WRITE_METHODS = new Set(['POST', 'PUT', 'PATCH', 'DELETE'])

/**
 * 序列化请求体。FormData 必须原样交给 fetch,由浏览器生成 multipart boundary;
 * 若走 JSON.stringify 会被压成 "{}" 并按 application/json 发出,后端收不到文件字段。
 */
function encodeBody(data: unknown): BodyInit | undefined {
  if (data === undefined) return undefined
  return data instanceof FormData ? data : JSON.stringify(data)
}

async function request<T>(
  url: string,
  options: RequestInit = {},
): Promise<T> {
  const method = (options.method ?? 'GET').toUpperCase()
  const headers = new Headers(options.headers)

  if (!headers.has('Content-Type') && !(options.body instanceof FormData)) {
    headers.set('Content-Type', 'application/json')
  }

  // Tell the backend which UI language to localize error messages into.
  // (The app's chosen locale, not the browser's Accept-Language default.)
  if (!headers.has('X-Pipewright-Locale')) {
    headers.set('X-Pipewright-Locale', currentLocale())
  }

  if (WRITE_METHODS.has(method)) {
    const csrfToken = getCookie('pipewright_csrf')
    if (csrfToken) {
      headers.set('X-CSRF-Token', csrfToken)
    }
  }

  let response: Response
  try {
    response = await fetch(url, { ...options, headers, credentials: 'same-origin' })
  } catch (err) {
    // Callers use AbortError to silence deliberate cancellation on unmount/target changes.
    if (err instanceof Error && err.name === 'AbortError') throw err
    // Network error — backend may not be up yet
    throw new HttpError(0, null, err instanceof Error ? err.message : 'Network error')
  }

  // Auth endpoints (login / session / logout) own their 401 handling:
  // the login form shows an inline error, the route guard treats it as
  // "not logged in". Only redirect for 401s on *other* protected calls.
  const isAuthEndpoint = url.includes('/api/auth/')

  if (response.status === 401 && !isAuthEndpoint) {
    resetOpsAuth()
    // Not logged in — redirect to login exactly once even if multiple
    // concurrent requests all return 401 simultaneously (统一出口见 utils/sessionExpired)。
    sessionExpired()
    // Return a never-resolving promise so callers don't see undefined
    if (url.startsWith('/api/ai/ops/')) throw new HttpError(401, null, 'Unauthorized')
    return new Promise<never>(() => undefined)
  }

  if (response.status === 204) {
    return undefined as T
  }

  let body: unknown
  const ct = response.headers.get('content-type') ?? ''
  if (ct.includes('application/json')) {
    body = await response.json()
  } else {
    body = await response.text()
  }

  if (!response.ok) {
    // Try to extract structured error envelope
    let apiError: ApiError | null = null
    if (typeof body === 'object' && body !== null && 'error' in body) {
      const e = (body as { error: unknown }).error
      if (typeof e === 'object' && e !== null && 'code' in e && 'message' in e) {
        apiError = e as ApiError
      }
    }
    throw new HttpError(
      response.status,
      apiError,
      apiError?.message ?? `HTTP ${response.status}`,
    )
  }

  return body as T
}

export const http = {
  get<T>(url: string, options?: RequestInit): Promise<T> {
    return request<T>(url, { ...options, method: 'GET' })
  },
  post<T>(url: string, data?: unknown, options?: RequestInit): Promise<T> {
    return request<T>(url, {
      ...options,
      method: 'POST',
      body: encodeBody(data),
    })
  },
  put<T>(url: string, data?: unknown, options?: RequestInit): Promise<T> {
    return request<T>(url, {
      ...options,
      method: 'PUT',
      body: encodeBody(data),
    })
  },
  patch<T>(url: string, data?: unknown, options?: RequestInit): Promise<T> {
    return request<T>(url, {
      ...options,
      method: 'PATCH',
      body: encodeBody(data),
    })
  },
  /** DELETE;data 为 undefined 时不带请求体(保持旧调用方行为不变)。 */
  delete<T>(url: string, data?: unknown, options?: RequestInit): Promise<T> {
    return request<T>(url, {
      ...options,
      method: 'DELETE',
      body: encodeBody(data),
    })
  },
  /** POST multipart/form-data（流式上传;boundary 由浏览器设置,CSRF 照常附带）。 */
  postForm<T>(url: string, form: FormData, options?: RequestInit): Promise<T> {
    return request<T>(url, { ...options, method: 'POST', body: form })
  },
}
