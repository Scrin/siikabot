import { useState, type KeyboardEvent, type PointerEvent } from 'react'
import { niceCeiling } from '../utils/chart'
import { formatExact } from '../utils/format'

export interface ChartColumn {
  key: string
  value: number
  /** What the value counts, such as "messages" */
  unit: string
  /** What the column is of, such as a day, with a note after it that the table dims */
  name: string
  note?: string
  /** Other figures of the column, shown under its value and in the table's last columns */
  details: { tooltip: string; cell: string }[]
}

interface ColumnChartProps {
  columns: ChartColumn[]
  /** What the chart shows, which also names both views for screen readers */
  title: string
  /** What each column is of, such as "day" */
  of: string
  /** The table's headings: what the columns are of, their value, and their details */
  headings: string[]
  /** The labels along the axis, spread evenly from its start to its end */
  axis: string[]
  /** The column the arrow keys start from */
  start: number
}

type View = 'chart' | 'table'

const VIEWS: readonly View[] = ['chart', 'table']

/** With more columns than this, the gaps between them would leave no room for the columns */
const MAX_GAPPED_COLUMNS = 100

/**
 * Counts as columns, each one's shown on hover, on tap or with the arrow keys, and the same counts as a
 * table for reading them all without hovering
 */
export function ColumnChart(props: ColumnChartProps) {
  const [view, setView] = useState<View>('chart')

  return (
    <figure className="space-y-2">
      <div className="flex items-center justify-between gap-2">
        <figcaption className="font-mono text-xs text-slate-400">{props.title}</figcaption>
        <div className="flex gap-1">
          {VIEWS.map((option) => (
            <button
              key={option}
              type="button"
              onClick={() => setView(option)}
              aria-pressed={view === option}
              className={`border px-2 py-0.5 font-mono text-xs capitalize transition-colors duration-200 ${
                view === option
                  ? 'border-purple-500/50 text-purple-300'
                  : 'border-slate-700/50 text-slate-400 hover:border-slate-600 hover:text-slate-300'
              }`}
            >
              {option}
            </button>
          ))}
        </div>
      </div>
      {view === 'chart' ? <Columns {...props} /> : <Table {...props} />}
    </figure>
  )
}

function Columns({ columns, title, of, axis, start }: ColumnChartProps) {
  const [active, setActive] = useState<number | null>(null)
  const ceiling = niceCeiling(Math.max(0, ...columns.map((column) => column.value)))
  const last = columns.length - 1

  const onKeyDown = (event: KeyboardEvent) => {
    if (event.key === 'Escape') {
      setActive(null)
      return
    }
    const current = active ?? start
    const moves: Record<string, number> = {
      ArrowLeft: current - 1,
      ArrowRight: current + 1,
      Home: 0,
      End: last,
    }
    if (!(event.key in moves)) {
      return
    }
    event.preventDefault()
    setActive(Math.min(last, Math.max(0, moves[event.key])))
  }

  // A tap leaves its column's counts showing, where a pointer that moves away hides them
  const onPointerLeave = (event: PointerEvent) => {
    if (event.pointerType !== 'touch') {
      setActive(null)
    }
  }

  const activeColumn = active === null ? undefined : columns[active]

  return (
    <div className="grid grid-cols-[auto_1fr] gap-x-2">
      {/* The scale: a gridline at a round number, and the baseline */}
      <div
        className="flex h-24 flex-col justify-between font-mono text-[10px] text-slate-400 tabular-nums"
        aria-hidden="true"
      >
        <span className="-translate-y-1/2">{formatExact(ceiling)}</span>
        <span className="translate-y-1/2">0</span>
      </div>
      <div
        tabIndex={0}
        role="group"
        aria-label={`${title}. Use the arrow keys to read each ${of}.`}
        onKeyDown={onKeyDown}
        onFocus={() => setActive((current) => current ?? start)}
        onBlur={() => setActive(null)}
        onPointerLeave={onPointerLeave}
        className={`relative flex h-24 items-end border-t border-b border-t-slate-800 border-b-slate-600 outline-none focus-visible:ring-1 focus-visible:ring-purple-400 ${
          columns.length > MAX_GAPPED_COLUMNS ? '' : 'gap-[2px]'
        }`}
      >
        {columns.map((column, index) => (
          <div
            key={column.key}
            data-testid={`activity-${of}`}
            onPointerEnter={() => setActive(index)}
            className="flex h-full min-w-0 flex-1 items-end justify-center"
          >
            <div
              className={`w-full max-w-6 rounded-t-[4px] transition-colors duration-150 ${
                index === active ? 'bg-purple-400' : 'bg-purple-500'
              }`}
              style={{
                height: column.value > 0 ? `max(2px, ${(column.value / ceiling) * 100}%)` : 0,
              }}
            />
          </div>
        ))}
        {activeColumn && active !== null && (
          <Tooltip column={activeColumn} position={(active + 0.5) / columns.length} />
        )}
      </div>
      <div />
      <div
        className="mt-1 flex justify-between font-mono text-[10px] text-slate-400"
        aria-hidden="true"
      >
        {axis.map((label) => (
          <span key={label}>{label}</span>
        ))}
      </div>
    </div>
  )
}

interface TooltipProps {
  column: ChartColumn
  /** Where the column is across the chart, from 0 to 1 */
  position: number
}

function Tooltip({ column, position }: TooltipProps) {
  // Near either edge the tooltip opens inwards, so it stays inside the chart
  const shift = position < 0.25 ? '0%' : position > 0.75 ? '-100%' : '-50%'

  return (
    <div
      role="status"
      className="pointer-events-none absolute bottom-full z-10 mb-1 border border-purple-500/40 bg-slate-950/95 px-2 py-1 font-mono text-xs whitespace-nowrap shadow-lg"
      style={{ left: `${position * 100}%`, transform: `translateX(${shift})` }}
    >
      <div className="text-slate-100">
        <span className="font-semibold">{formatExact(column.value)}</span> {column.unit}
      </div>
      {column.details.map((detail) => (
        <div key={detail.tooltip} className="text-slate-400">
          {detail.tooltip}
        </div>
      ))}
      <div className="text-slate-400">
        {column.name}
        {column.note && ` ${column.note}`}
      </div>
    </div>
  )
}

function Table({ columns, title, headings }: ColumnChartProps) {
  return (
    <div className="max-h-56 overflow-y-auto border border-slate-700/50">
      <table className="w-full font-mono text-xs">
        <caption className="sr-only">{title}</caption>
        <thead className="sticky top-0 bg-slate-900 text-slate-400">
          <tr>
            {headings.map((heading, index) => (
              <th
                key={heading}
                scope="col"
                className={`px-3 py-1.5 font-normal ${index === 0 ? 'text-left' : 'text-right'}`}
              >
                {heading}
              </th>
            ))}
          </tr>
        </thead>
        <tbody className="text-slate-300 tabular-nums">
          {columns.map((column) => (
            <tr key={column.key} className="border-t border-slate-800">
              <td className="px-3 py-1">
                {column.name}
                {column.note && <span className="text-slate-400"> {column.note}</span>}
              </td>
              <td className="px-3 py-1 text-right">{formatExact(column.value)}</td>
              {column.details.map((detail) => (
                <td key={detail.tooltip} className="px-3 py-1 text-right">
                  {detail.cell}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}
