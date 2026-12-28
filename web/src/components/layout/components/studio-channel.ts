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
import {
  communitySsoCallback,
  communitySsoSearchSchema,
} from '@/features/auth/lib/community-sso-search'
import { api } from '@/lib/api'

// A fresh transferable port ties this exchange to the document and this click.
export function prepareStudio(frame: Window, origin: string, subject: string) {
  const { port1, port2 } = new MessageChannel()
  const abort = new AbortController()
  const close = () => {
    abort.abort()
    port1.close()
  }
  function receive(timeout = 20000) {
    return new Promise<Record<string, unknown>>((resolve, reject) => {
      const cancel = () => {
        clearTimeout(timer)
        reject(new Error('Studio unavailable'))
      }
      const timer = setTimeout(cancel, timeout)
      abort.signal.addEventListener('abort', cancel, { once: true })
      port1.addEventListener(
        'message',
        ({ data }) => {
          clearTimeout(timer)
          abort.signal.removeEventListener('abort', cancel)
          if (!data || data.error) cancel()
          else resolve(data)
        },
        { once: true }
      )
      port1.start()
    })
  }
  const prepared = receive()
  // The launch may fail before the preparation finishes.
  void prepared.catch(() => {})
  frame.postMessage(
    { type: 'studio-start', subject },
    { targetOrigin: origin, transfer: [port2] }
  )
  async function finish(launchId: string, check: () => void) {
    const result = await prepared
    check()
    if (!/^[A-Za-z0-9_-]{43}$/.test(launchId)) throw new Error('Bad launch')
    if (result.ready === true) {
      port1.postMessage({ ready: true })
    } else {
      const search = communitySsoSearchSchema.parse({
        launch_id: launchId,
        client_id: origin,
        redirect_uri: `${origin}/api/account/gateway/callback`,
        response_type: 'code',
        scope: 'chat_session',
        expected_subject: subject,
        state: result.state,
        code_challenge: result.challenge,
        code_challenge_method: 'S256',
      })
      const { data } = await api.post('/api/studio-sso/authorize', search, {
        skipErrorHandler: true,
        signal: abort.signal,
      })
      check()
      const callback = new URL(communitySsoCallback(data.redirect_uri, search))
      port1.postMessage({
        state: search.state,
        code: callback.searchParams.get('code'),
      })
    }
    if ((await receive()).authenticated !== true) {
      throw new Error('Login failed')
    }
    const { kind, draft } = await receive(300000)
    check()
    if (
      (kind !== 'image' && kind !== 'video') ||
      typeof draft !== 'string' ||
      (draft && !/^[a-f0-9-]{36}$/.test(draft))
    ) {
      throw new Error('Invalid draft')
    }
    return `${origin}/create${kind === 'video' ? '/video' : ''}${draft ? `#draft=${draft}` : ''}`
  }
  return { close, finish }
}
