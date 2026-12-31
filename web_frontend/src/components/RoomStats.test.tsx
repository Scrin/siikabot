import { describe, it, expect, vi } from 'vitest'
import userEvent from '@testing-library/user-event'
import { fireEvent, render, screen, within } from '../test/test-utils'
import { RoomStats } from './RoomStats'
import type { RoomStatsResponse } from '../api/types'
import { activityFixture, detailsFixture, personFixture, roomStatsFixture } from '../test/statsFixtures'

function renderStats(stats: RoomStatsResponse | undefined, overrides: { isRefreshing?: boolean } = {}) {
  const onDaysChange = vi.fn()
  render(
    <RoomStats
      stats={stats}
      isLoading={false}
      isRefreshing={overrides.isRefreshing ?? false}
      error={null}
      days={7}
      onDaysChange={onDaysChange}
    />
  )
  return { onDaysChange }
}

describe('RoomStats', () => {
  it("should sum up the period's activity", () => {
    renderStats(roomStatsFixture())

    expect(screen.getByText('42')).toBeInTheDocument()
    expect(screen.getByText('6.0')).toBeInTheDocument()
    expect(screen.getByText('30')).toBeInTheDocument()
    expect(screen.getByText('Tue 2026-10-06')).toBeInTheDocument()
    expect(screen.getByText('158')).toBeInTheDocument()
    expect(screen.getByText('Text messages per day')).toBeInTheDocument()
  })

  it('should rank the people since counting began, marking anyone not in the room', () => {
    renderStats(roomStatsFixture())

    expect(screen.getByText('Most messages · all time')).toBeInTheDocument()
    expect(
      screen.getByText('14 people have sent 3,541 text messages since 2026-01-31')
    ).toBeInTheDocument()

    const rows = screen.getAllByRole('listitem')
    expect(rows[0]).toHaveTextContent('Bob')
    expect(rows[0]).toHaveTextContent('(@bob:example.com)')
    expect(rows[0]).toHaveTextContent('1,204 · 34%')
    expect(rows[1]).toHaveTextContent('@carol:example.com')
    expect(rows[1]).toHaveTextContent('(not in room)')
  })

  it('should show where the viewer stands when they are not in the list', () => {
    renderStats(roomStatsFixture())

    expect(screen.getByText('You: #4 of 14 · 233 messages · 6.6%')).toBeInTheDocument()
  })

  it('should mark the viewer in the list when they are in it', () => {
    const stats = roomStatsFixture()
    stats.people.me = personFixture()
    renderStats(stats)

    expect(screen.getAllByRole('listitem')[0]).toHaveTextContent('(you)')
    expect(screen.queryByText(/^You:/)).not.toBeInTheDocument()
  })

  it('should show what was sent in the period, and who did the most of it', () => {
    renderStats(roomStatsFixture())

    const sent = within(screen.getByRole('region', { name: 'What was sent' }))
    expect(sent.getByText('Replies').nextElementSibling).toHaveTextContent('11')
    expect(sent.getByText('Media').nextElementSibling).toHaveTextContent('5')
    expect(sent.getByText('4 images, 1 video')).toBeInTheDocument()
    expect(sent.getByText('Emoji').nextElementSibling).toHaveTextContent('23')
    expect(sent.getByText('With /me').nextElementSibling).toHaveTextContent('7')
    expect(sent.getByText('To the bot').nextElementSibling).toHaveTextContent('12')
    expect(sent.getByText('8 reactions to it')).toBeInTheDocument()
    expect(sent.getByText('Conversations').nextElementSibling).toHaveTextContent('13')
    expect(sent.getByText('Longest message, characters').nextElementSibling).toHaveTextContent('Bob1,204')
    expect(sent.getByText('Most to the bot').nextElementSibling).toHaveTextContent('Alice10')
    expect(sent.getByText('Most questions').nextElementSibling).toHaveTextContent('Alice8')
    expect(sent.getByText('Most reactions received').nextElementSibling).toHaveTextContent('Bob and 1 other7')
    expect(sent.queryByText(/These have been counted since/)).not.toBeInTheDocument()
  })

  it('should show at which hours the messages were sent', () => {
    renderStats(roomStatsFixture())

    const hours = screen.getAllByTestId('activity-hour')
    expect(hours).toHaveLength(24)
    fireEvent.pointerEnter(hours[21])
    const tooltip = screen.getByRole('status')
    expect(tooltip).toHaveTextContent('30 messages')
    expect(tooltip).toHaveTextContent("75% of the period's")
    expect(tooltip).toHaveTextContent('21:00–22:00')
  })

  it('should say why the hours are left out when too few people wrote', () => {
    renderStats(roomStatsFixture({ details: detailsFixture({ hours: null }) }))

    expect(screen.queryAllByTestId('activity-hour')).toHaveLength(0)
    expect(screen.getByText(/at least three people wrote/)).toBeInTheDocument()
  })

  it('should show what was sent in a room without any text messages', () => {
    const pictures = roomStatsFixture({
      activity: activityFixture({ first_day: null, messages: 0, busiest: null, daily: [] }),
      details: detailsFixture({ messages: 0, people_count: 0, hours: null, top: [] }),
    })
    pictures.people = { ...pictures.people, counted_since: null, people_count: 0, top: [], me: null }
    renderStats(pictures)

    expect(screen.queryByText('No messages counted in this room yet')).not.toBeInTheDocument()
    expect(screen.getByText('4 images, 1 video')).toBeInTheDocument()
    expect(screen.queryByText(/at least three people wrote/)).not.toBeInTheDocument()
  })

  it('should rank the people over the period when asked to', async () => {
    const user = userEvent.setup()
    renderStats(roomStatsFixture())

    await user.click(screen.getByRole('button', { name: 'Period' }))
    expect(screen.getByText('Most messages · last 7 days')).toBeInTheDocument()
    expect(screen.getByText('2 people have sent 40 text messages since 2026-10-04')).toBeInTheDocument()
    const rows = screen.getAllByRole('listitem')
    expect(rows).toHaveLength(2)
    expect(rows[0]).toHaveTextContent('Bob')
    expect(rows[0]).toHaveTextContent('25 · 63%3 active days')
    expect(rows[1]).toHaveTextContent('1 active day')

    await user.click(screen.getByRole('button', { name: 'All time' }))
    expect(screen.getByText('Most messages · all time')).toBeInTheDocument()
  })

  it('should say when what was sent has been counted only since later than the messages', () => {
    renderStats(roomStatsFixture({ details: detailsFixture({ first_day: '2026-10-08', from: '2026-10-08' }) }))

    expect(
      screen.getByText('These have been counted since 2026-10-08, so they start then.')
    ).toBeInTheDocument()
  })

  it('should leave out what was sent before any of it has been counted', () => {
    renderStats(
      roomStatsFixture({ details: detailsFixture({ first_day: null, messages: 0, top: [], leaders: [] }) })
    )

    expect(screen.queryByRole('region', { name: 'What was sent' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Period' })).not.toBeInTheDocument()
    expect(screen.getByText('Most messages · all time')).toBeInTheDocument()
  })

  it('should say when the period starts later because counting began later', () => {
    const daily = activityFixture().daily.slice(4)
    renderStats(roomStatsFixture({ activity: activityFixture({ first_day: '2026-10-08', from: '2026-10-08', daily }) }))

    expect(
      screen.getByText('Counting began on 2026-10-08, so the period starts then.')
    ).toBeInTheDocument()
  })

  it('should pick another period', async () => {
    const user = userEvent.setup()
    const { onDaysChange } = renderStats(roomStatsFixture())

    await user.click(screen.getByRole('button', { name: '90d' }))
    expect(onDaysChange).toHaveBeenCalledWith(90)
  })

  it("should dim the previous period's figures while the new ones load", () => {
    renderStats(roomStatsFixture(), { isRefreshing: true })

    expect(screen.getByText('Text messages per day').closest('.opacity-50')).not.toBeNull()
  })

  it('should say when nothing has been counted in the room', () => {
    const empty = roomStatsFixture({
      details: detailsFixture({ first_day: null, messages: 0, hours: null, top: [], leaders: [] }),
      activity: activityFixture({ first_day: null, messages: 0, busiest: null, daily: [] }),
    })
    empty.people = { ...empty.people, counted_since: null, people_count: 0, top: [], me: null }
    renderStats(empty)

    expect(screen.getByText('No messages counted in this room yet')).toBeInTheDocument()
  })

  it('should show loading and failure', () => {
    const { rerender } = render(
      <RoomStats stats={undefined} isLoading isRefreshing={false} error={null} days={30} onDaysChange={vi.fn()} />
    )
    expect(screen.getByText('Loading stats...')).toBeInTheDocument()

    rerender(
      <RoomStats
        stats={undefined}
        isLoading={false}
        isRefreshing={false}
        error={new Error('Failed')}
        days={30}
        onDaysChange={vi.fn()}
      />
    )
    expect(screen.getByText('Failed to load stats')).toBeInTheDocument()
  })
})
