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
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { CHANNEL_TYPE_NEW_API } from '../../../constants'
import { channelsQueryKeys } from '../../../lib'
import { channelSchema } from '../../../types'
import { ChannelsProvider } from '../../channels-provider'
import { ChannelMutateDrawer } from '../channel-mutate-drawer'
import { balanceQueryAuxiliaryResponse } from './balance-query-test-fixtures'
import { BalanceQueryTestRouter } from './balance-query-test-router'

const previousUser = useAuthStore.getState().auth.user
let queryClient: QueryClient

afterEach(() => {
  cleanup()
  queryClient?.clear()
  useAuthStore.getState().auth.setUser(previousUser)
})

test('switching a custom balance query from POST to GET clears its body and saves', async () => {
  const channel = channelSchema.parse({
    id: 1,
    type: CHANNEL_TYPE_NEW_API,
    key: '',
    status: 1,
    name: 'Balance query upstream',
    created_time: 0,
    test_time: 0,
    response_time: 0,
    balance_updated_time: 0,
    base_url: 'https://upstream.example',
    models: 'gpt-test',
    group: 'default',
    settings: JSON.stringify({
      balance_query: {
        mode: 'custom',
        method: 'POST',
        url: '/balance',
        body: '{"q":1}',
        extract: 'response.balance',
      },
    }),
  })
  queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  queryClient.setQueryData(channelsQueryKeys.detail(channel.id), {
    success: true,
    data: channel,
  })
  queryClient.setQueryData(['groups'], { success: true, data: ['default'] })
  queryClient.setQueryData(['channel_models'], {
    success: true,
    data: [{ id: 'gpt-test' }],
  })
  queryClient.setQueryData(['prefill_groups', 'model'], {
    success: true,
    data: [],
  })
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'root', role: ROLE.SUPER_ADMIN })
  vi.spyOn(api, 'get').mockImplementation(async (url) => {
    const auxiliary = balanceQueryAuxiliaryResponse(url)
    if (auxiliary) return auxiliary
    if (url === '/api/user/2fa/status' || url === '/api/user/passkey') {
      return { data: { success: true, data: { enabled: false } } }
    }
    if (url === '/api/channel/1') {
      return { data: { success: true, data: channel } }
    }
    throw new Error(`Unexpected request: ${url}`)
  })
  const update = vi
    .spyOn(api, 'put')
    .mockResolvedValue({ data: { success: true } })
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={queryClient}>
      <BalanceQueryTestRouter>
        <ChannelsProvider>
          <ChannelMutateDrawer
            open
            currentRow={channel}
            onOpenChange={vi.fn()}
          />
        </ChannelsProvider>
      </BalanceQueryTestRouter>
    </QueryClientProvider>
  )

  await user.click(await screen.findByRole('tab', { name: /^Other Settings/ }))
  expect(
    await screen.findByRole('textbox', { name: 'Request Body' })
  ).toHaveValue('{"q":1}')
  await user.click(screen.getByRole('combobox', { name: 'HTTP Method' }))
  await user.click(screen.getByRole('option', { name: 'GET' }))
  expect(
    screen.queryByRole('textbox', { name: 'Request Body' })
  ).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'Update Channel' }))

  await waitFor(() => expect(update).toHaveBeenCalled())
  const payload = update.mock.calls[0][1] as { settings: string }
  expect(JSON.parse(payload.settings).balance_query).toEqual({
    mode: 'custom',
    method: 'GET',
    url: '/balance',
    extract: 'response.balance',
  })
})
