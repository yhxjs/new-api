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
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, test } from 'vitest'

import {
  ChannelModelCard,
  type ModelChannelInstance,
} from '../components/channel-model-card'

const clients: QueryClient[] = []

afterEach(() => {
  clients.splice(0).forEach((client) => client.clear())
})

function instance(
  totalExecutions: number,
  passRate = 100
): ModelChannelInstance {
  return {
    channelId: totalExecutions + 1,
    channelName: `Node ${totalExecutions}`,
    model: {
      model_name: 'test-model',
      enabled: true,
      total_executions: totalExecutions,
      pass_rate: passRate,
      avg_latency_ms: totalExecutions > 0 ? 800 : 0,
      probes: [
        {
          probe_id: 'logic',
          probe_name: 'Logic Probe',
          pass_rate: passRate,
          slots: [totalExecutions > 0 ? 1 : 0],
        },
      ],
    },
  }
}

function renderCard(
  instances: ModelChannelInstance[],
  options?: { isAdmin?: boolean; canReadLogs?: boolean; canOperate?: boolean }
) {
  const client = new QueryClient()
  clients.push(client)
  return render(
    <QueryClientProvider client={client}>
      <ChannelModelCard
        modelName='test-model'
        instances={instances}
        isAdmin={options?.isAdmin}
        canReadLogs={options?.canReadLogs}
        canOperate={options?.canOperate}
      />
    </QueryClientProvider>
  )
}

test('a model with zero executions shows no data instead of healthy or 100%', () => {
  renderCard([instance(0)])

  expect(screen.queryByText('Healthy')).toBeNull()
  expect(screen.queryAllByText(/100\.0%/)).toHaveLength(0)
  expect(screen.getAllByText('No Data')).toHaveLength(4)
})

test('an unexecuted node does not dilute the executed node health or latency', () => {
  renderCard([instance(5, 60), instance(0)])

  expect(screen.getByText('60.0%')).toBeVisible()
  expect(screen.getByText('Critical Issue')).toBeVisible()
  expect(screen.getAllByText('800ms')).toHaveLength(2)
  expect(screen.queryByText('100.0% Pass')).toBeNull()
})

test('a probe without occupied timeline slots shows no data on an executed model', () => {
  const node = instance(5)
  node.model.probes.push({
    probe_id: 'unused',
    probe_name: 'Unexecuted Probe',
    pass_rate: 100,
    total_executions: 0,
    slots: [0, 0],
  })
  renderCard([node])

  expect(screen.getByText('Healthy')).toBeVisible()
  expect(screen.getAllByText('100.0% Pass')).toHaveLength(1)
  expect(screen.getByText('No Data')).toBeVisible()
})

test('selecting an empty slot on a second probe does not leak another probe snapshot', async () => {
  const user = userEvent.setup()
  const node = instance(3)
  node.model.latest_snapshot = {
    time: '2026-10-12T10:05:00Z',
    status: 1,
    probe_name: 'Logic Probe',
    latency_ms: 310,
    token_count: 40,
  }
  node.model.probes.push({
    probe_id: 'unexecuted',
    probe_name: 'Second Probe',
    pass_rate: 100,
    total_executions: 0,
    slots: [{ status: 0 }, { status: 0 }],
  })
  renderCard([node])

  const secondProbeSlots = screen.getAllByRole('button', {
    name: /Second Probe -/,
  })
  await user.click(secondProbeSlots[1])

  expect(screen.getByText('No Test Data')).toBeVisible()
  expect(screen.queryByText('310ms')).toBeNull()
})

test('an aggregate timeline without executions shows no data', () => {
  const node = instance(0)
  node.model.probes = []
  renderCard([node])

  expect(screen.getByText('Aggregated Probes')).toBeVisible()
  expect(screen.queryAllByText(/100\.0%/)).toHaveLength(0)
})

test('an aggregate timeline retains measured pass rate when executions exist', () => {
  const node = instance(5, 60)
  node.model.probes = []
  renderCard([node])

  expect(screen.getByText('60.0% Pass')).toBeVisible()
})

test('the named toggle exposes its state and supports keyboard collapse and expansion', async () => {
  const user = userEvent.setup()
  renderCard([instance(5)])

  const toggle = screen.getByRole('button', { name: 'Collapse: test-model' })
  expect(toggle).toHaveAttribute('aria-expanded', 'true')
  const detailsId = toggle.getAttribute('aria-controls')
  expect(detailsId).toBeTruthy()
  expect(document.querySelector(`[id="${detailsId}"]`)).toContainElement(
    screen.getByText('Node 5')
  )

  await user.tab()
  expect(toggle).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(toggle).toHaveAccessibleName('Expand: test-model')
  expect(toggle).toHaveAttribute('aria-expanded', 'false')
  expect(screen.queryByText('Node 5')).toBeNull()

  await user.keyboard(' ')
  expect(toggle).toHaveAccessibleName('Collapse: test-model')
  expect(toggle).toHaveAttribute('aria-expanded', 'true')
  expect(document.querySelector(`[id="${detailsId}"]`)).toContainElement(
    screen.getByText('Node 5')
  )
})

test('clicking a slot updates the diagnosis panel to that specific execution', async () => {
  const user = userEvent.setup()
  const node = instance(2)
  node.model.probes[0].slots = [
    ...Array(58).fill({ status: 0 }),
    {
      id: 101,
      time: '2026-10-12T10:00:00Z',
      status: 2,
      latency_ms: 450,
      token_count: 35,
      reasoning_tokens: 15,
      detail: 'Mismatched output on earlier run',
    },
    {
      id: 102,
      time: '2026-10-12T10:05:00Z',
      status: 1,
      latency_ms: 220,
      token_count: 50,
      reasoning_tokens: 25,
      detail: '',
    },
  ]
  renderCard([node])

  // By default, the latest slot (index 59, id 102) is selected
  expect(screen.getByText('220ms')).toBeVisible()
  expect(screen.getByText('Verified / Passed')).toBeVisible()

  // Timeline renders 60 slots
  const buttons = screen.getAllByRole('button', { name: /Logic Probe -/ })
  expect(buttons).toHaveLength(60)
  expect(buttons[0]).toHaveAccessibleName(
    'Logic Probe - 59 runs ago - No Data'
  )

  // Click on slot 58 (id 101)
  await user.click(buttons[58])

  // The diagnosis panel updates to id 101's details
  expect(screen.getByText('450ms')).toBeVisible()
  expect(screen.getByText('Mismatched / Degraded')).toBeVisible()
  expect(screen.getByText(/"Mismatched output on earlier run"/)).toBeVisible()

  // Clicking an empty slot (slot 0) displays No Data for time label and diagnosis
  await user.click(buttons[0])
  expect(screen.getAllByText('No Data').length).toBeGreaterThanOrEqual(1)
  expect(
    screen.getByText('No test data recorded for this slot.')
  ).toBeVisible()
})

test('clicking the logs button next to average latency opens the paginated logs dialog', async () => {
  const user = userEvent.setup()
  const node = instance(5)
  renderCard([node], { isAdmin: true, canReadLogs: true })

  expect(screen.getByText('Avg Latency:')).toBeVisible()
  expect(screen.getAllByText('800ms')).toHaveLength(2)
  const logsButton = screen.getByRole('button', { name: 'Logs' })
  expect(logsButton).toBeVisible()

  await user.click(logsButton)
  expect(
    await screen.findByRole('heading', {
      name: 'Degradation Probe Logs: test-model',
    })
  ).toBeVisible()
})

test('admin users see the protocol badge when configured on the model', () => {
  const node = instance(5)
  node.model.protocol = 'anthropic'
  renderCard([node], { isAdmin: true })

  expect(screen.getByText('anthropic')).toBeVisible()
})

test('non-admin users do not see the protocol badge even if configured', () => {
  const node = instance(5)
  node.model.protocol = 'anthropic'
  renderCard([node], { isAdmin: false })

  expect(screen.queryByText('anthropic')).toBeNull()
})

test('admins without ChannelRead permission do not see protocol or reasoning badges', () => {
  const node = instance(5)
  node.model.protocol = 'anthropic'
  node.model.reasoning_effort = 'high'
  renderCard([node], { isAdmin: true, canReadLogs: false })

  expect(screen.queryByText('anthropic')).toBeNull()
  expect(screen.queryByText('Thinking: high')).toBeNull()
  expect(screen.queryByText('Configured Reasoning Effort:')).toBeNull()
  expect(screen.queryByText('#6')).toBeNull()
})

test('non-admin users do not see logs button or payload view', () => {
  const node = instance(5)
  renderCard([node], { isAdmin: false, canReadLogs: false })

  expect(screen.queryByRole('button', { name: 'Logs' })).toBeNull()
  expect(screen.queryByText('View Complete Payload')).toBeNull()
})

test('adapts safely when probe slots array has non-standard length', () => {
  const node = instance(3)
  // Provide 24 slots legacy data
  node.model.probes[0].slots = [
    ...Array(23).fill({ status: 0 }),
    {
      id: 888,
      time: '2026-10-12T11:00:00Z',
      status: 1,
      latency_ms: 180,
      token_count: 20,
      reasoning_tokens: 0,
      detail: '',
    },
  ]
  renderCard([node])

  const buttons = screen.getAllByRole('button', { name: /Logic Probe -/ })
  expect(buttons).toHaveLength(24)
  // The last slot should be selected and visible
  expect(screen.getByText('180ms')).toBeVisible()
  expect(screen.getByText('Verified / Passed')).toBeVisible()
})

test('reasoning latency shows N/A when reasoning_tokens is zero and shows estimate when reasoning_tokens is positive', async () => {
  const user = userEvent.setup()
  const node = instance(2)
  node.model.reasoning_effort = 'high'
  node.model.probes[0].slots = [
    {
      id: 201,
      time: '2026-10-12T10:00:00Z',
      status: 1,
      latency_ms: 400,
      token_count: 50,
      reasoning_tokens: 30,
      detail: '',
    },
    {
      id: 202,
      time: '2026-10-12T10:05:00Z',
      status: 1,
      latency_ms: 300,
      token_count: 20,
      reasoning_tokens: 0,
      detail: '',
    },
  ]
  renderCard([node], { isAdmin: true })

  // Latest slot has reasoning_tokens = 0, so Reasoning Latency should be N/A instead of ~210ms
  expect(screen.queryByText('~210ms')).toBeNull()
  expect(screen.getByText('N/A')).toBeVisible()

  // Switch to earlier slot with reasoning_tokens = 30 and latency_ms = 400
  const buttons = screen.getAllByRole('button', { name: /Logic Probe -/ })
  await user.click(buttons[0])
  expect(screen.getByText('~280ms')).toBeVisible()
})
