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
import { expect, test } from 'vitest'

import { calculateDashboardStats } from '../stats'

test('keeps Claude cache totals separate from the server total and never adds GPT cache reads twice', () => {
  const result = calculateDashboardStats([
    {
      created_at: 1735689600,
      model_name: 'claude-sonnet-4-5',
      quota: 200,
      count: 1,
      token_used: 253317,
      cache_read_tokens: 171446,
      cache_creation_tokens: 76175,
    },
    {
      created_at: 1735689600,
      model_name: 'gpt-5',
      quota: 100,
      count: 1,
      token_used: 150635,
      cache_read_tokens: 142336,
      cache_creation_tokens: 0,
    },
  ])

  expect(result).toEqual({
    totalQuota: 300,
    totalCount: 2,
    totalTokens: 403952,
    totalCacheReadTokens: 313782,
    totalCacheCreationTokens: 76175,
  })
})
