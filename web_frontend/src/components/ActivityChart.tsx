import type { DayCounts } from '../api/types'
import { weekdayOf } from '../utils/dateTime'
import { formatExact } from '../utils/format'
import { ColumnChart, type ChartColumn } from './ColumnChart'

interface ActivityChartProps {
  /** Every day of the period, oldest first */
  daily: DayCounts[]
  /** Today's date, whose counts are still growing */
  today: string
  /** What the chart shows, which also names both views for screen readers */
  title: string
}

/** Text messages per day, with the words in them */
export function ActivityChart({ daily, today, title }: ActivityChartProps) {
  const last = daily[daily.length - 1].date

  return (
    <ColumnChart
      columns={daily.map((day) => dayColumn(day, today))}
      title={title}
      of="day"
      headings={['Day', 'Messages', 'Words']}
      axis={[daily[0].date, last === today ? 'today' : last]}
      start={daily.length - 1}
    />
  )
}

function dayColumn(day: DayCounts, today: string): ChartColumn {
  return {
    key: day.date,
    value: day.messages,
    unit: day.messages === 1 ? 'message' : 'messages',
    name: `${weekdayOf(day.date)} ${day.date}`,
    note: day.date === today ? '(today, so far)' : undefined,
    details: [{ tooltip: `${formatExact(day.words)} words`, cell: formatExact(day.words) }],
  }
}
