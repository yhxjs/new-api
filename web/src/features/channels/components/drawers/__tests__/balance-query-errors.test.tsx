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

test.each([
  {
    mode: 'Custom',
    error: 'Extract expression is required for custom balance queries',
    field: 'Extract Expression',
  },
  {
    mode: 'New API /api/user/self',
    error: 'Access token is required for user API balance queries',
    field: 'Access Token',
  },
])(
  'saving $mode with missing required fields expands their hidden errors',
  async (testCase) => {
    queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity } },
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
      throw new Error(`Unexpected request: ${url}`)
    })
    const create = vi
      .spyOn(api, 'post')
      .mockResolvedValue({ data: { success: true } })
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(
      function (this: HTMLElement) {
        return new DOMRect(0, this.id === 'channel-form' ? 0 : 200, 100, 100)
      }
    )
    const user = userEvent.setup()
    render(
      <QueryClientProvider client={queryClient}>
        <BalanceQueryTestRouter>
          <ChannelsProvider>
            <ChannelMutateDrawer
              open
              currentRow={null}
              onOpenChange={vi.fn()}
            />
          </ChannelsProvider>
        </BalanceQueryTestRouter>
      </QueryClientProvider>
    )
    await user.click(await screen.findByRole('option', { name: /^New API / }))
    await user.type(
      screen.getByRole('textbox', { name: 'Name *' }),
      'New upstream'
    )
    await user.type(
      screen.getByRole('textbox', { name: 'Base URL' }),
      'https://upstream.example'
    )
    await user.type(
      screen.getByRole('textbox', { name: 'API Key *' }),
      'sk-test'
    )
    await user.type(
      screen.getByRole('combobox', {
        name: 'Select models or add custom ones',
      }),
      'gpt-test,'
    )
    await user.keyboard('{Escape}')
    expect(screen.getByRole('button', { name: 'gpt-test' })).toBeVisible()
    const otherSettings = screen.getByRole('tab', { name: /^Other Settings/ })
    await user.click(otherSettings)
    await user.click(
      screen.getByRole('combobox', { name: 'Balance Query Mode' })
    )
    await user.click(screen.getByRole('option', { name: testCase.mode }))
    if (testCase.mode !== 'Custom') {
      await user.type(screen.getByRole('textbox', { name: 'User ID' }), '42')
    }
    await user.click(screen.getByRole('tab', { name: /^Connection & Models/ }))
    expect(otherSettings).toHaveAttribute('aria-selected', 'false')
    await user.click(screen.getByRole('button', { name: 'Create Channel' }))

    await waitFor(() =>
      expect(screen.getByLabelText(testCase.field)).toHaveAttribute(
        'aria-invalid',
        'true'
      )
    )
    expect(await screen.findByText(testCase.error)).toBeVisible()
    expect(otherSettings).toHaveAttribute('aria-selected', 'true')
    expect(screen.getByLabelText(testCase.field)).toHaveAttribute(
      'aria-invalid',
      'true'
    )
    expect(create).not.toHaveBeenCalled()
  },
  15000
)
