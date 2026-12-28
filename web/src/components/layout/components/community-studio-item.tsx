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
import { useQuery } from '@tanstack/react-query'
import { Loader2, Sparkles, X } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Button } from '@/components/ui/button'
import { SidebarMenuButton, SidebarMenuItem } from '@/components/ui/sidebar'
import type { CommunitySsoConfig } from '@/features/auth/lib/community-sso-search'
import { webLaunchUrl } from '@/features/auth/lib/web-launch'
import { api } from '@/lib/api'
import { useAuthStore } from '@/stores/auth-store'

import { prepareStudio } from './studio-channel'

export function CommunityStudioItem({ label }: { label: string }) {
  const { t } = useTranslation()
  const [busy, setBusy] = useState(false)
  const dialog = useRef<HTMLDialogElement>(null)
  const frame = useRef<HTMLIFrameElement>(null)
  const ready = useRef(false)
  const active = useRef<ReturnType<typeof prepareStudio> | null>(null)
  const attempt = useRef(0)
  const [version, setVersion] = useState(0)
  const userId = useAuthStore((state) => state.auth.user?.id)
  const { data } = useQuery({
    queryKey: ['community-studio-config'],
    queryFn: async () =>
      (
        await api.get<CommunitySsoConfig>('/api/community-sso/config', {
          skipErrorHandler: true,
        })
      ).data,
    staleTime: 300000,
    retry: false,
    enabled: Boolean(userId),
    meta: { errorToast: false },
  })
  const origin = data?.creation_origin
  function reset() {
    attempt.current++
    if (active.current) {
      active.current.close()
      active.current = null
      ready.current = false
      dialog.current?.close()
      setVersion((v) => v + 1)
    }
    setBusy(false)
  }
  useEffect(() => {
    function onReady(event: MessageEvent) {
      if (
        event.origin === origin &&
        event.source === frame.current?.contentWindow &&
        event.data === 'studio-ready-v1'
      ) {
        ready.current = true
      }
    }
    window.addEventListener('message', onReady)
    window.addEventListener('pageshow', reset)
    return () => {
      window.removeEventListener('message', onReady)
      window.removeEventListener('pageshow', reset)
      ready.current = false
      reset()
    }
  }, [origin, userId])
  if (
    !userId ||
    (!data?.creation_config_error && !origin?.startsWith('https://'))
  ) {
    return null
  }
  return (
    <SidebarMenuItem>
      <SidebarMenuButton
        tooltip={label}
        disabled={busy}
        aria-busy={busy}
        onClick={async () => {
          if (busy) return
          if (data?.creation_config_error || !origin) {
            toast.error(
              t('Creation Studio is misconfigured. Contact your administrator.')
            )
            return
          }
          setBusy(true)
          const current = ++attempt.current
          const check = () => {
            if (
              current !== attempt.current ||
              useAuthStore.getState().auth.user?.id !== userId
            ) {
              throw new Error('Account changed')
            }
          }
          function begin() {
            if (
              !ready.current ||
              !frame.current?.contentWindow ||
              !dialog.current?.showModal ||
              !origin
            ) {
              return
            }
            active.current = prepareStudio(
              frame.current.contentWindow,
              origin,
              String(userId)
            )
            dialog.current.showModal()
          }
          try {
            begin()
            const result = await api.post<{
              success: boolean
              data?: { launch_id: string; creation_origin: string }
            }>(
              '/api/studio-sso/launch',
              { expected_subject: String(userId) },
              { skipErrorHandler: true }
            )
            const launch = result.data.data
            check()
            if (
              !result.data.success ||
              launch?.creation_origin !== origin ||
              typeof launch.launch_id !== 'string'
            ) {
              throw new Error('Invalid community launch')
            }
            if (!active.current) begin()
            const target = active.current
              ? await active.current.finish(launch.launch_id, check)
              : webLaunchUrl(origin, userId, launch.launch_id)
            check()
            window.location.assign(target)
          } catch {
            if (current !== attempt.current) return
            reset()
            toast.error(t('Login failed'))
          }
        }}
      >
        {busy ? (
          <Loader2 className='shrink-0 animate-spin' />
        ) : (
          <Sparkles className='shrink-0' />
        )}
        <span className='min-w-0 flex-1 truncate'>{label}</span>
      </SidebarMenuButton>
      {/* Keep the same browsing context mounted while closed for prewarming. */}
      {origin &&
        URL.canParse(origin) &&
        new URL(origin).origin === origin &&
        origin !== window.location.origin &&
        !data?.creation_config_error &&
        createPortal(
          <dialog
            ref={dialog}
            aria-label={label}
            onCancel={reset}
            className='fixed inset-0 m-0 h-dvh max-h-none w-screen max-w-none border-0 p-0'
          >
            <iframe
              key={`${origin}:${userId}:${version}`}
              title={label}
              ref={frame}
              className='h-full w-full border-0'
              referrerPolicy='no-referrer'
              // oxlint-disable-next-line react/iframe-missing-sandbox -- Cross-origin only; the bridge needs its own cookies and tab storage.
              sandbox='allow-scripts allow-same-origin'
              src={`${origin}/studio-entry.html`}
            />
            <Button
              variant='ghost'
              size='icon'
              aria-label={t('Close')}
              onClick={reset}
              className='absolute end-4 top-4'
            >
              <X />
            </Button>
          </dialog>,
          document.body
        )}
    </SidebarMenuItem>
  )
}
