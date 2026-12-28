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
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { communitySsoSearchSchema } from '../community-sso-search'
import { consumeWebLaunch, webLaunchUrl } from '../web-launch'

const studio = 'https://studio.example.test'
beforeEach(() => {
  const store = new Map<string, string>()
  vi.stubGlobal('sessionStorage', {
    getItem: store.get.bind(store),
    setItem: store.set.bind(store),
    removeItem: store.delete.bind(store),
  })
})
afterEach(() => {
  vi.unstubAllGlobals()
  vi.useRealTimers()
})
it('binds silent authorization to one tab click, user and destination', () => {
  const start = new URL(webLaunchUrl(studio, 17, 'Q'.repeat(43)))
  const id = start.searchParams.get('launch_id') ?? ''
  expect(id).toBe('Q'.repeat(43))
  expect(start.pathname).toBe('/api/account/gateway/start')
  expect(communitySsoSearchSchema.shape.launch_id.parse(id)).toBe(id)
  expect(consumeWebLaunch(id, studio, '18')).toBe(false)
  expect(consumeWebLaunch(id, `${studio}.invalid`, '17')).toBe(false)
  expect(consumeWebLaunch(id, studio, '17')).toBe(true)
  expect(consumeWebLaunch(id, studio, '17')).toBe(false)
})
it('rejects expired clicks and insecure destinations', () => {
  vi.useFakeTimers()
  const id =
    new URL(webLaunchUrl(studio, 17, 'Q'.repeat(43))).searchParams.get(
      'launch_id'
    ) ?? ''
  vi.advanceTimersByTime(600001)
  expect(consumeWebLaunch(id, studio, '17')).toBe(false)
  expect(() =>
    webLaunchUrl('http://studio.example.test', 17, 'Q'.repeat(43))
  ).toThrow()
})
