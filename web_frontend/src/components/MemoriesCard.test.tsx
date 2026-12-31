import { describe, it, expect, vi, beforeEach } from 'vitest'
import userEvent from '@testing-library/user-event'
import { render, screen } from '../test/test-utils'
import { MemoriesCard } from './MemoriesCard'
import * as queries from '../api/queries'
import type { MemoryResponse } from '../api/types'

vi.mock('../api/queries', () => ({
  useMemories: vi.fn(),
  useDeleteMemory: vi.fn(),
  useDeleteAllMemories: vi.fn(),
}))

vi.mock('../hooks/useReducedMotion', () => ({
  useReducedMotion: () => true, // Disable animations for testing
}))

const createdAt = '2026-09-25T14:02:00Z'

/** A memory the person asked for, saved in a direct chat */
function memory(overrides: Partial<MemoryResponse> = {}): MemoryResponse {
  return {
    id: 1,
    memory: 'likes tea',
    source: 'requested',
    room_id: null,
    created_at: createdAt,
    updated_at: createdAt,
    ...overrides,
  }
}

function mockMemories(memories: MemoryResponse[]) {
  vi.mocked(queries.useMemories).mockReturnValue({
    isLoading: false,
    data: { memories },
    error: null,
  } as unknown as ReturnType<typeof queries.useMemories>)
}

describe('MemoriesCard', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    const idleMutation = { mutateAsync: vi.fn(), isPending: false, isError: false, error: null }
    vi.mocked(queries.useDeleteMemory).mockReturnValue(
      idleMutation as unknown as ReturnType<typeof queries.useDeleteMemory>
    )
    vi.mocked(queries.useDeleteAllMemories).mockReturnValue(
      idleMutation as unknown as ReturnType<typeof queries.useDeleteAllMemories>
    )
  })

  describe('loading state', () => {
    it('should show loading spinner', () => {
      vi.mocked(queries.useMemories).mockReturnValue({
        isLoading: true,
        data: undefined,
        error: null,
      } as ReturnType<typeof queries.useMemories>)

      render(<MemoriesCard />)
      expect(screen.getByText('Loading memories...')).toBeInTheDocument()
    })
  })

  describe('error state', () => {
    it('should show error message', () => {
      vi.mocked(queries.useMemories).mockReturnValue({
        isLoading: false,
        data: undefined,
        error: new Error('Failed'),
      } as ReturnType<typeof queries.useMemories>)

      render(<MemoriesCard />)
      expect(screen.getByText('Failed to load memories')).toBeInTheDocument()
    })
  })

  describe('empty state', () => {
    it('should show no memories message', () => {
      mockMemories([])

      render(<MemoriesCard />)
      expect(screen.getByText('No memories stored')).toBeInTheDocument()
    })
  })

  describe('where a memory is used', () => {
    it('should say a memory saved in a direct chat is used in direct chats only', () => {
      mockMemories([memory()])

      render(<MemoriesCard />)
      expect(screen.getByText('likes tea')).toBeInTheDocument()
      expect(screen.getByText('direct chats only')).toBeInTheDocument()
      expect(screen.queryByText(', to anyone there, and in direct chats')).not.toBeInTheDocument()
    })

    it('should name the room a group memory is known in, to anyone there, along with direct chats', () => {
      mockMemories([
        memory({
          id: 2,
          memory: 'prefers metric units',
          room_id: '!group:example.com',
          room_name: 'Siika HQ',
        }),
      ])

      render(<MemoriesCard />)
      expect(screen.getByText('Siika HQ')).toBeInTheDocument()
      expect(screen.getByText('(!group:example.com)')).toBeInTheDocument()
      expect(screen.getByText(', to anyone there, and in direct chats')).toBeInTheDocument()
      expect(screen.queryByText('direct chats only')).not.toBeInTheDocument()
    })

    it('should show the room ID when the room has no name', () => {
      mockMemories([
        memory({ id: 3, memory: 'owes Bob a coffee', room_id: '!unnamed:example.com' }),
      ])

      render(<MemoriesCard />)
      expect(screen.getByText('!unnamed:example.com')).toBeInTheDocument()
      expect(screen.getByText(', to anyone there, and in direct chats')).toBeInTheDocument()
    })

    it('should explain how memories are scoped', () => {
      mockMemories([memory()])

      render(<MemoriesCard />)
      expect(
        screen.getByText(/A memory saved in a group room is known to the bot there, whoever is talking to it/)
      ).toBeInTheDocument()
      expect(screen.getByText(/Only you can have your memories deleted/)).toBeInTheDocument()
    })
  })

  describe('where a memory is from', () => {
    it('should mark what the bot noticed on its own, and say when it revised it', () => {
      mockMemories([
        memory({ memory: 'prefers short answers', source: 'noticed', updated_at: '2026-10-02T08:15:00Z' }),
      ])

      render(<MemoriesCard />)
      expect(screen.getByText('Noticed by the bot')).toBeInTheDocument()
      expect(screen.getByText(/· revised/)).toBeInTheDocument()
    })

    it('should not mark what the person asked for', () => {
      mockMemories([memory()])

      render(<MemoriesCard />)
      expect(screen.queryByText('Noticed by the bot')).not.toBeInTheDocument()
      expect(screen.queryByText(/· revised/)).not.toBeInTheDocument()
    })

    it('should explain that the bot notices things, and that it can be asked not to', () => {
      mockMemories([memory()])

      render(<MemoriesCard />)
      expect(screen.getByText(/the bot notices things about you from what you write/)).toBeInTheDocument()
      expect(screen.getByText(/ask it not to in the room or direct chat in question/)).toBeInTheDocument()
    })
  })

  describe('clearing', () => {
    // Clearing from a group room only clears that room's memories. Clearing here clears every
    // memory, wherever it was saved, so the confirmation says so.
    it('should warn that clearing all removes memories in every room', async () => {
      const user = userEvent.setup()
      mockMemories([
        memory(),
        memory({ id: 2, memory: 'prefers metric units', room_id: '!group:example.com' }),
      ])

      render(<MemoriesCard />)
      await user.click(screen.getByText('Clear all'))

      expect(screen.getByText(/Clear all, in every room\?/)).toBeInTheDocument()
      expect(
        screen.getByText(/also clears requests not to remember something/)
      ).toBeInTheDocument()
    })
  })
})
