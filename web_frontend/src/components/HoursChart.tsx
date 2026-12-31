import { formatShare } from '../utils/format'
import { ColumnChart } from './ColumnChart'

interface HoursChartProps {
  /** The text messages sent in each hour of the day, 0 to 23, in the bot's time zone */
  hours: number[]
}

/** The hour as a clock shows it, such as 07:00 */
const clock = (hour: number) => `${String(hour).padStart(2, '0')}:00`

/** When a room's text messages are sent, by the hour of the day */
export function HoursChart({ hours }: HoursChartProps) {
  const total = hours.reduce((sum, messages) => sum + messages, 0)

  return (
    <ColumnChart
      columns={hours.map((messages, hour) => {
        const share = formatShare(total > 0 ? messages / total : 0)
        return {
          key: String(hour),
          value: messages,
          unit: messages === 1 ? 'message' : 'messages',
          name: `${clock(hour)}–${clock((hour + 1) % 24)}`,
          details: [{ tooltip: `${share} of the period's`, cell: share }],
        }
      })}
      title="Text messages by the hour of the day"
      of="hour"
      headings={['Hour', 'Messages', 'Share']}
      axis={['00', '06', '12', '18', '24']}
      start={0}
    />
  )
}
