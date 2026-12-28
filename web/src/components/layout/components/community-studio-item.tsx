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
import { Loader2, Sparkles } from 'lucide-react'
import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { SidebarMenuButton, SidebarMenuItem } from '@/components/ui/sidebar'
import type { CommunitySsoConfig } from '@/features/auth/lib/community-sso-search'
import { webLaunchUrl } from '@/features/auth/lib/web-launch'
import { api } from '@/lib/api'
import { useAuthStore } from '@/stores/auth-store'

export function CommunityStudioItem({ label }: { label: string }) {
  const { t } = useTranslation()
  const [busy, setBusy] = useState(false)
  useEffect(() => {
    // Browsers can restore the previous page with its button still disabled.
    const reset = () => setBusy(false)
    window.addEventListener('pageshow', reset)
    return () => window.removeEventListener('pageshow', reset)
  }, [])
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
          try {
            const result = await api.post<{
              success: boolean
              data?: { launch_id: string; creation_origin: string }
            }>(
              '/api/studio-sso/launch',
              { expected_subject: String(userId) },
              { skipErrorHandler: true }
            )
            const launch = result.data.data
            if (
              !result.data.success ||
              launch?.creation_origin !== origin ||
              typeof launch.launch_id !== 'string' ||
              useAuthStore.getState().auth.user?.id !== userId
            ) {
              throw new Error('Invalid community launch')
            }
            window.location.assign(
              webLaunchUrl(origin, userId, launch.launch_id)
            )
          } catch {
            setBusy(false)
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
    </SidebarMenuItem>
  )
}
