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
import { useTranslation } from 'react-i18next'

import {
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
} from '@/components/ui/tooltip'

import {
  DEGRADATION_TIMELINE_SLOTS,
  type DegradationSlotItem,
} from '../types'

type TimelineStripProps = {
  slots?: (number | DegradationSlotItem)[] // 60 slots (index 0 is oldest, index 59 is newest)
  probeName?: string
  selectedSlotIdx?: number
  onSelectSlot?: (slotIdx: number) => void
}

function normalizeSlotItem(
  item: number | DegradationSlotItem | undefined
): DegradationSlotItem {
  if (typeof item === 'number') {
    return { status: item }
  }
  return item ?? { status: 0 }
}

function getSlotColor(status: number, interactive = false) {
  switch (status) {
    case 1:
      return 'bg-emerald-500 hover:bg-emerald-400'
    case 2:
      return interactive
        ? 'bg-amber-500 hover:bg-amber-400'
        : 'bg-amber-500 hover:bg-amber-400 animate-pulse'
    case 3:
    case 4:
      return 'bg-rose-500 hover:bg-rose-400'
    default:
      return interactive
        ? 'bg-muted/70 hover:bg-muted border border-border/40'
        : 'bg-muted/70 hover:bg-muted'
  }
}

export function TimelineStrip(props: TimelineStripProps) {
  const { t } = useTranslation()
  const slots = props.slots || Array(DEGRADATION_TIMELINE_SLOTS).fill(0)

  if (props.onSelectSlot) {
    const onSelectSlot = props.onSelectSlot
    const probePrefix = props.probeName ? `${props.probeName} - ` : ''
    return (
      <div className='flex w-full items-center gap-0.5 sm:gap-1'>
        {slots.map((item, sIdx) => {
          const slotObj = normalizeSlotItem(item)
          const status = slotObj.status
          const isSelected = props.selectedSlotIdx === sIdx
          const runsAgo = slots.length - 1 - sIdx
          const positionLabel =
            runsAgo === 0
              ? t('Latest')
              : t('{{count}} runs ago', { count: runsAgo })
          const slotLabel =
            status === 0
              ? `${probePrefix}${positionLabel} - ${t('No Data')}`
              : `${probePrefix}${positionLabel}`

          return (
            <button
              // oxlint-disable-next-line react/no-array-index-key
              key={`slot-${sIdx}`}
              type='button'
              aria-label={slotLabel}
              onClick={() => onSelectSlot(sIdx)}
              className={`h-5 flex-1 min-w-0 cursor-pointer rounded-[2px] transition outline-none ${getSlotColor(
                status,
                true
              )} ${
                isSelected
                  ? 'ring-offset-background z-10 scale-110 ring-2 ring-blue-500 ring-offset-2'
                  : ''
              }`}
            />
          )
        })}
      </div>
    )
  }

  const getSlotDesc = (
    item: number | DegradationSlotItem,
    idx: number,
    total: number
  ) => {
    const status = typeof item === 'number' ? item : item.status
    let statusLabel = t('No Data')
    if (status === 1) statusLabel = t('Passed (100%)')
    if (status === 2) statusLabel = t('Mismatched / Degraded')
    if (status === 3) statusLabel = t('Execution Error')
    if (status === 4) statusLabel = t('Request Timeout')

    if (total === 24) {
      const hoursAgo = 23 - idx
      const timeLabel =
        hoursAgo === 0
          ? t('Current Hour')
          : t('{{count}}h ago', { count: hoursAgo })
      return `${timeLabel}: ${statusLabel}`
    }

    const runsAgo = total - 1 - idx
    let timeLabel =
      runsAgo === 0 ? t('Latest') : t('{{count}} runs ago', { count: runsAgo })
    if (typeof item === 'object' && item.time) {
      const created = new Date(item.time)
      if (!Number.isNaN(created.getTime())) {
        timeLabel = new Intl.DateTimeFormat(undefined, {
          month: 'short',
          day: 'numeric',
          hour: '2-digit',
          minute: '2-digit',
        }).format(created)
      }
    }

    return `${timeLabel}: ${statusLabel}`
  }

  return (
    <TooltipProvider delay={100}>
      <div className='flex w-full items-center gap-1 sm:gap-1.5'>
        {slots.map((item, idx) => {
          const status = typeof item === 'number' ? item : item.status
          const slotDescription = getSlotDesc(item, idx, slots.length)
          return (
            // oxlint-disable-next-line react/no-array-index-key
            <Tooltip key={`slot-${idx}`}>
              <TooltipTrigger
                aria-label={
                  props.probeName
                    ? `${props.probeName}: ${slotDescription}`
                    : slotDescription
                }
                className={`h-4.5 flex-1 cursor-pointer rounded-[3px] transition ${getSlotColor(
                  status
                )}`}
              />
              <TooltipContent side='top' className='font-mono text-[11px]'>
                <div className='space-y-0.5'>
                  {props.probeName && (
                    <div className='text-[10px] font-semibold opacity-80'>
                      {props.probeName}
                    </div>
                  )}
                  <div>{slotDescription}</div>
                </div>
              </TooltipContent>
            </Tooltip>
          )
        })}
      </div>
    </TooltipProvider>
  )
}
