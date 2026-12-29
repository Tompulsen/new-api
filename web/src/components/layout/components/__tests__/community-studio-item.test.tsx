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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { toast } from 'sonner'
import { afterEach, expect, it, vi } from 'vitest'

import { SidebarMenu, SidebarProvider } from '@/components/ui/sidebar'
import { consumeWebLaunch } from '@/features/auth/lib/web-launch'
import { api } from '@/lib/api'
import { useAuthStore } from '@/stores/auth-store'

import { CommunityStudioItem } from '../community-studio-item'

const origin = 'https://community.example'
const launchId = 'L'.repeat(43)
const success = {
  data: {
    success: true,
    data: { launch_id: launchId, creation_origin: origin },
  },
}
function mockNavigation() {
  const assign = vi.fn()
  vi.stubGlobal(
    'window',
    Object.create(window, { location: { value: { assign } } })
  )
  return assign
}

afterEach(() => {
  vi.unstubAllGlobals()
  sessionStorage.clear()
  cleanup()
  vi.restoreAllMocks()
  vi.clearAllMocks()
  useAuthStore.getState().auth.reset()
})

async function renderStudio(origin: string, configError = false) {
  useAuthStore.getState().auth.setUser({ id: 27, username: 'alice', role: 1 })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      creation_origin: origin,
      creation_config_error: configError,
      studio_origin: 'https://old.example',
    },
  })
  render(
    <QueryClientProvider client={client}>
      <SidebarProvider>
        <SidebarMenu>
          <CommunityStudioItem label='Creation Studio' />
        </SidebarMenu>
      </SidebarProvider>
    </QueryClientProvider>
  )
  await waitFor(() =>
    expect(client.getQueryState(['community-studio-config'])?.status).toBe(
      'success'
    )
  )
  return client
}

it('recovers from a stalled launch and ignores its late response after retry', async () => {
  const client = await renderStudio(origin)
  const button = await screen.findByRole('button', { name: 'Creation Studio' })
  const assign = mockNavigation()
  let release!: () => void
  vi.spyOn(api, 'post')
    .mockResolvedValue(success)
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          release = () => resolve(success)
        })
    )
  const hint = vi.spyOn(toast, 'message').mockReturnValue('opening')
  const dismiss = vi.spyOn(toast, 'dismiss')
  const error = vi.spyOn(toast, 'error').mockReturnValue('error')
  vi.useFakeTimers()
  try {
    fireEvent.click(button)
    expect(button).toHaveAttribute('aria-busy', 'true')
    await act(() => vi.advanceTimersByTimeAsync(2999))
    expect(hint).not.toHaveBeenCalled()
    await act(() => vi.advanceTimersByTimeAsync(1))
    expect(hint).toHaveBeenCalledTimes(1)
    await act(() => vi.advanceTimersByTimeAsync(17000))
    expect(dismiss).toHaveBeenCalledWith('opening')
    expect(error).toHaveBeenCalledOnce()
    expect(button).toHaveAttribute('aria-busy', 'false')
    await act(async () => {
      fireEvent.click(button)
    })
    expect(assign).toHaveBeenCalledOnce()
    await act(async () => release())
    expect(assign).toHaveBeenCalledOnce()
  } finally {
    vi.useRealTimers()
    client.clear()
  }
})

it('uses the server-issued launch exactly once for a double click and binds the active tab', async () => {
  const client = await renderStudio(origin)
  const post = vi.spyOn(api, 'post').mockResolvedValue(success)
  const assign = mockNavigation()
  expect(post).not.toHaveBeenCalled()
  await userEvent
    .setup()
    .dblClick(await screen.findByRole('button', { name: 'Creation Studio' }))
  expect(post).toHaveBeenCalledTimes(1)
  expect(post).toHaveBeenCalledWith(
    '/api/studio-sso/launch',
    { expected_subject: '27' },
    expect.anything()
  )
  expect(assign).toHaveBeenCalledTimes(1)
  expect(assign).toHaveBeenCalledWith(
    `${origin}/api/account/gateway/start?launch_id=${launchId}&subject=27`
  )
  expect(consumeWebLaunch(launchId, origin, '27')).toBe(true)
  client.clear()
})
it('uses only the trusted frame and skips authorize for a verified existing session', async () => {
  const client = await renderStudio(origin)
  const post = vi.spyOn(api, 'post').mockResolvedValue(success)
  const bridge = document.querySelector('iframe')
  const frame = bridge?.contentWindow
  if (!frame) throw new Error('Missing studio entry')
  expect(document.querySelector('dialog')).toBeNull()
  expect(bridge).not.toBeVisible()
  const send = vi
    .spyOn(frame, 'postMessage')
    .mockImplementation((_data, options) => {
      expect(options?.targetOrigin).toBe(origin)
      const port = options?.transfer?.[0] as MessagePort
      port.postMessage({ ready: true })
      port.close()
    })
  window.dispatchEvent(
    new MessageEvent('message', {
      origin,
      source: frame,
      data: 'studio-ready-v1',
    })
  )
  expect(send).not.toHaveBeenCalled()
  expect(post).not.toHaveBeenCalled()
  const assign = mockNavigation()
  await userEvent
    .setup()
    .click(await screen.findByRole('button', { name: 'Creation Studio' }))
  await waitFor(() => expect(assign).toHaveBeenCalledWith(`${origin}/create`))
  expect(bridge).not.toBeVisible()
  expect(post).toHaveBeenCalledTimes(1)
  expect(send).toHaveBeenCalledTimes(1)
  client.clear()
})

it('explains configuration errors rather than hiding the entry', async () => {
  const client = await renderStudio('', true)
  const post = vi.spyOn(api, 'post').mockResolvedValue(success)
  const error = vi.spyOn(toast, 'error').mockReturnValue('test')
  await userEvent
    .setup()
    .click(await screen.findByRole('button', { name: 'Creation Studio' }))
  expect(post).not.toHaveBeenCalled()
  expect(error).toHaveBeenCalledWith(
    'Creation Studio is misconfigured. Contact your administrator.'
  )
  client.clear()
})
it.each([
  { ...success.data.data, creation_origin: 'https://other.example' },
  { ...success.data.data, launch_id: 'bad' },
])('refuses an invalid server launch and allows a retry', async (data) => {
  const client = await renderStudio(origin)
  vi.spyOn(api, 'post').mockResolvedValue({ data: { success: true, data } })
  const error = vi.spyOn(toast, 'error').mockReturnValue('test')
  const assign = mockNavigation()
  const button = await screen.findByRole('button', { name: 'Creation Studio' })
  await userEvent.setup().click(button)
  await waitFor(() => expect(error).toHaveBeenCalled())
  expect(assign).not.toHaveBeenCalled()
  expect(button).toBeEnabled()
  expect(consumeWebLaunch(launchId, origin, '27')).toBe(false)
  client.clear()
})
it.each(['', 'http://community.example'])(
  'never falls back to the old Web when the community URL is unavailable (%s)',
  async (origin) => {
    const client = await renderStudio(origin)
    expect(
      screen.queryByRole('button', { name: 'Creation Studio' })
    ).not.toBeInTheDocument()
    client.clear()
  }
)
