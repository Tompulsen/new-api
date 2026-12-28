/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
const key = 'community.studio.launch'

export function webLaunchUrl(origin: string, userId: number, id: string) {
  const url = new URL('/api/account/gateway/start', origin)
  if (
    url.protocol !== 'https:' ||
    url.origin !== origin ||
    !Number.isSafeInteger(userId) ||
    userId < 1 ||
    !/^[A-Za-z0-9_-]{43}$/.test(id)
  ) {
    throw new Error('Invalid Web destination')
  }
  sessionStorage.setItem(
    key,
    JSON.stringify({
      id,
      origin,
      subject: String(userId),
      expires: Date.now() + 600000,
    })
  )
  url.searchParams.set('launch_id', id)
  url.searchParams.set('subject', String(userId))
  return url.href
}

// Only a click in this tab can skip the usual studio confirmation.
export function consumeWebLaunch(id: string, origin: string, subject: string) {
  try {
    const value = JSON.parse(sessionStorage.getItem(key) || 'null')
    if (
      !value ||
      value.id !== id ||
      value.origin !== origin ||
      value.subject !== subject ||
      !(value.expires > Date.now())
    ) {
      return false
    }
    sessionStorage.removeItem(key)
    return true
  } catch {
    return false
  }
}
