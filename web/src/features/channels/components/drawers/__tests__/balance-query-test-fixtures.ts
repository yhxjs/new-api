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
export function balanceQueryAuxiliaryResponse(url: string) {
  if (url === '/api/verify/methods') {
    return {
      data: {
        success: true,
        data: {
          scope: 'channel.key.read',
          methods: [{ method: 'session', available: true }],
          oauth_providers: [],
          password_encryption_enabled: false,
        },
      },
    }
  }
  if (url === '/api/channel/default_base_urls') {
    return { data: { success: true, data: {} } }
  }
  if (url === '/api/task_plugin_options') {
    return { data: { success: true, data: [] } }
  }
  if (url === '/api/request_plugin/instances') {
    return { data: { success: true, data: { instances: [] } } }
  }
  return undefined
}

export const channelVerificationProof = {
  data: {
    success: true,
    data: {
      proof_token: 'channel-proof',
      method: 'session',
      scope: 'channel.key.read',
      expires_at: 4102444800,
    },
  },
}
