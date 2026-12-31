import { useState } from 'react'
import { motion } from 'framer-motion'
import type {
  Leader,
  LeaderKind,
  PeriodPerson,
  PersonStats,
  RoomStatsResponse,
  SentCounts,
} from '../api/types'
import { formatDateTime, weekdayOf } from '../utils/dateTime'
import { formatCount, formatExact, formatShare } from '../utils/format'
import { ActivityChart } from './ActivityChart'
import { HoursChart } from './HoursChart'
import { PeriodSelector } from './PeriodSelector'
import { RankedBars, type RankedBar } from './RankedBars'
import { Stat } from './Stat'

const PERIODS = [7, 30, 90, 365] as const

/** What the ranking of a room's people covers: the period picked, or everything since counting began */
type RankingScope = 'period' | 'all'

const leaderLabels: Record<LeaderKind, string> = {
  streak: 'Most days in a row',
  conversations_started: 'Most conversations started',
  replies: 'Most replies',
  replies_received: 'Most replies received',
  longest_message: 'Longest message, characters',
  questions: 'Most questions',
  links: 'Most links',
  media: 'Most media',
  stickers: 'Most stickers',
  emoji: 'Most emoji',
  emotes: 'Most /me messages',
  reactions: 'Most reactions given',
  reactions_received: 'Most reactions received',
  edits: 'Most edits',
  bot_messages: 'Most to the bot',
}

interface RoomStatsProps {
  stats: RoomStatsResponse | undefined
  isLoading: boolean
  /** The stats shown are still the previous period's, while the new ones load */
  isRefreshing: boolean
  error: Error | null
  days: number
  onDaysChange: (days: number) => void
}

/**
 * A room's message stats: its activity over a period, what was sent in it, when and by whom, and the
 * counts of its people since counting began. Those have no breakdown by date, and what was sent has been
 * counted only since later, which is said when the period begins before it.
 */
export function RoomStats({
  stats,
  isLoading,
  isRefreshing,
  error,
  days,
  onDaysChange,
}: RoomStatsProps) {
  const [scope, setScope] = useState<RankingScope>('all')

  if (isLoading) {
    return (
      <div className="flex items-center gap-2 text-slate-400">
        <motion.div
          className="h-3 w-3 rounded-full border-2 border-purple-500 border-t-transparent"
          animate={{ rotate: 360 }}
          transition={{ duration: 1, repeat: Infinity, ease: 'linear' }}
        />
        <span className="font-mono text-xs">Loading stats...</span>
      </div>
    )
  }

  if (error) {
    return <div className="font-mono text-xs text-rose-400">Failed to load stats</div>
  }

  if (!stats) {
    return null
  }

  const { activity, details, people } = stats
  const hasDetails = details.first_day !== null
  if (activity.first_day === null && people.counted_since === null && !hasDetails) {
    return (
      <div className="font-mono text-xs text-slate-500">No messages counted in this room yet</div>
    )
  }

  const perDay = activity.daily.length > 0 ? activity.messages / activity.daily.length : 0
  const refreshing = `transition-opacity duration-200 ${isRefreshing ? 'opacity-50' : ''}`
  const ranking = scope === 'period' ? periodRanking(stats) : allTimeRanking(stats)

  return (
    <div className="space-y-5">
      <section aria-label="Activity" className="space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h4 className="font-mono text-xs tracking-wider text-slate-400 uppercase">Activity</h4>
          <PeriodSelector periods={PERIODS} value={days} onChange={onDaysChange} />
        </div>
        <div className={`space-y-3 ${refreshing}`}>
          <div className="grid grid-cols-2 gap-3 @md:grid-cols-4">
            <Stat label="Messages" value={formatCount(activity.messages)} />
            <Stat label="A day" value={perDay.toFixed(1)} />
            <Stat
              label="Busiest day"
              value={activity.busiest ? formatCount(activity.busiest.messages) : '–'}
              detail={
                activity.busiest
                  ? `${weekdayOf(activity.busiest.date)} ${activity.busiest.date}`
                  : undefined
              }
            />
            <Stat label="Words" value={formatCount(activity.words)} />
          </div>
          {activity.daily.length > 0 && (
            <ActivityChart
              daily={activity.daily}
              today={activity.to}
              title="Text messages per day"
            />
          )}
          {activity.first_day && activity.daily.length < activity.days && (
            <p className="font-mono text-xs text-slate-400">
              Counting began on {activity.first_day}, so the period starts then.
            </p>
          )}
        </div>
      </section>

      {hasDetails && (
        <section aria-label="What was sent" className={`space-y-3 ${refreshing}`}>
          <h4 className="font-mono text-xs tracking-wider text-slate-400 uppercase">
            What was sent
          </h4>
          <SentStats sent={details.sent} botReactions={details.bot_reactions} />
          {details.hours && <HoursChart hours={details.hours} />}
          {details.messages > 0 && !details.hours && (
            <p className="font-mono text-xs text-slate-400">
              The hours are shown for a period in which at least three people wrote, so that they
              never show when one person is around.
            </p>
          )}
          {details.leaders.length > 0 && <Leaders leaders={details.leaders} />}
          {details.from > activity.from && (
            <p className="font-mono text-xs text-slate-400">
              These have been counted since {details.first_day}, so they start then.
            </p>
          )}
        </section>
      )}

      {people.counted_since && (
        <section aria-label="Most messages" className="space-y-3">
          <div className="space-y-1">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h4 className="font-mono text-xs tracking-wider text-slate-400 uppercase">
                Most messages · {scope === 'all' ? 'all time' : `last ${days} days`}
              </h4>
              {hasDetails && (
                <div className="flex gap-2">
                  {(['period', 'all'] as const).map((option) => (
                    <button
                      key={option}
                      type="button"
                      onClick={() => setScope(option)}
                      aria-pressed={scope === option}
                      className={`border px-2 py-1 font-mono text-xs transition-colors duration-200 ${
                        scope === option
                          ? 'border-purple-500/50 bg-purple-500/20 text-purple-300'
                          : 'border-slate-700/50 text-slate-400 hover:border-slate-600 hover:text-slate-300'
                      }`}
                    >
                      {option === 'all' ? 'All time' : 'Period'}
                    </button>
                  ))}
                </div>
              )}
            </div>
            <p className="font-mono text-xs text-slate-400">{ranking.summary}</p>
          </div>
          <div className={`space-y-3 ${scope === 'period' ? refreshing : ''}`}>
            <RankedBars bars={ranking.bars} label="People with the most messages in this room" />
            {ranking.me && <p className="font-mono text-xs text-slate-300">{ranking.me}</p>}
          </div>
        </section>
      )}
    </div>
  )
}

interface SentStatsProps {
  sent: SentCounts
  botReactions: number
}

/** How much was sent of each kind besides text messages, and to the bot */
function SentStats({ sent, botReactions }: SentStatsProps) {
  const media = [
    { count: sent.images, one: 'image', many: 'images' },
    { count: sent.videos, one: 'video', many: 'videos' },
    { count: sent.audio, one: 'audio', many: 'audio' },
    { count: sent.files, one: 'file', many: 'files' },
  ].filter(({ count }) => count > 0)

  return (
    <div className="grid grid-cols-2 gap-3 @md:grid-cols-4">
      <Stat label="Conversations" value={formatCount(sent.conversations)} />
      <Stat label="Replies" value={formatCount(sent.replies)} />
      <Stat label="In threads" value={formatCount(sent.thread_messages)} />
      <Stat label="With a question" value={formatCount(sent.questions)} />
      <Stat label="With a link" value={formatCount(sent.links)} />
      <Stat
        label="Media"
        value={formatCount(sent.images + sent.videos + sent.audio + sent.files)}
        detail={
          media
            .map(({ count, one, many }) => `${formatCount(count)} ${count === 1 ? one : many}`)
            .join(', ') || undefined
        }
      />
      <Stat label="Stickers" value={formatCount(sent.stickers)} />
      <Stat label="Emoji" value={formatCount(sent.emoji)} />
      <Stat label="With /me" value={formatCount(sent.emotes)} />
      <Stat label="Edits" value={formatCount(sent.edits)} />
      <Stat label="Reactions" value={formatCount(sent.reactions)} />
      <Stat
        label="To the bot"
        value={formatCount(sent.bot_messages)}
        detail={`${formatCount(botReactions)} ${botReactions === 1 ? 'reaction' : 'reactions'} to it`}
      />
    </div>
  )
}

/** Who did the most of each kind of thing over the period */
function Leaders({ leaders }: { leaders: Leader[] }) {
  return (
    <dl
      aria-label="Who did the most of each"
      className="grid grid-cols-1 gap-x-6 gap-y-1.5 text-xs @md:grid-cols-2"
    >
      {leaders.map((leader) => (
        <div key={leader.kind} className="flex items-baseline justify-between gap-3">
          <dt className="shrink-0 font-mono text-slate-400">{leaderLabels[leader.kind]}</dt>
          <dd className="min-w-0 text-right">
            <span className="break-words text-slate-200">
              {leader.display_name || leader.user_id}
            </span>
            {leader.tied > 0 && (
              <span className="text-slate-400">
                {' '}
                and {formatExact(leader.tied)} {leader.tied === 1 ? 'other' : 'others'}
              </span>
            )}
            <span className="ml-2 font-mono text-slate-300 tabular-nums">
              {formatExact(leader.count)}
            </span>
          </dd>
        </div>
      ))}
    </dl>
  )
}

/** A ranking of a room's people, as it's shown */
interface Ranking {
  summary: string
  bars: RankedBar[]
  /** Where the viewer stands, when they aren't among the bars */
  me?: string
}

/** The people with the most messages since counting began */
function allTimeRanking({ people }: RoomStatsResponse): Ranking {
  const me = people.me
  const since = people.counted_since
    ? ` since ${formatDateTime(new Date(people.counted_since)).slice(0, 10)}`
    : ''
  return {
    summary: `${peopleHave(people.people_count)} sent ${formatExact(people.messages)} text messages${since}`,
    bars: people.top.map((person) => personBar(person, me)),
    me: standing(people.top, me, people.people_count),
  }
}

/** The people with the most messages over the period, from when they have been counted by day */
function periodRanking({ details }: RoomStatsResponse): Ranking {
  const me = details.me
  return {
    summary:
      details.people_count > 0
        ? `${peopleHave(details.people_count)} sent ${formatExact(details.messages)} text messages since ${details.from}`
        : `No text messages counted since ${details.from}`,
    bars: details.top.map((person) => ({
      ...personBar(person, me),
      detail: `${formatExact(person.active_days)} active ${person.active_days === 1 ? 'day' : 'days'}`,
    })),
    me: standing(details.top, me, details.people_count),
  }
}

function peopleHave(count: number): string {
  return `${formatExact(count)} ${count === 1 ? 'person has' : 'people have'}`
}

/** What people have in both rankings */
type RankedPerson = Pick<
  PersonStats & PeriodPerson,
  'user_id' | 'display_name' | 'in_room' | 'rank' | 'messages' | 'words' | 'share'
>

function standing(
  top: RankedPerson[],
  me: RankedPerson | null,
  peopleCount: number
): string | undefined {
  if (!me || top.some((person) => person.user_id === me.user_id)) {
    return undefined
  }
  return `You: #${me.rank} of ${formatExact(peopleCount)} · ${formatExact(me.messages)} messages · ${formatShare(me.share)}`
}

function personBar(person: RankedPerson, me: RankedPerson | null): RankedBar {
  let note: string | undefined
  if (person.user_id === me?.user_id) {
    note = '(you)'
  } else if (!person.in_room) {
    note = '(not in room)'
  }

  return {
    key: person.user_id,
    rank: person.rank,
    label: person.display_name || person.user_id,
    id: person.display_name ? person.user_id : undefined,
    note,
    value: person.messages,
    valueLabel: `${formatExact(person.messages)} · ${formatShare(person.share)}`,
    detail: `${formatCount(person.words)} words`,
    muted: !person.in_room,
  }
}
