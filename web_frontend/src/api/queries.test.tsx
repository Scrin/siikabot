import { describe, it, expect, vi, beforeEach } from 'vitest'
import { renderHook, waitFor } from '@testing-library/react'
import type { ReactNode } from 'react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  useHealthCheck,
  useMetrics,
  useReminders,
  useDeleteReminder,
  useRooms,
  useWebhooks,
  useCreateWebhook,
  useUpdateWebhook,
  useDeleteWebhook,
  queryKeys,
} from './queries'
import { AuthProvider } from '../context/AuthContext'
import * as client from './client'

vi.mock('./client', () => ({
  fetchHealthCheck: vi.fn(),
  fetchMetrics: vi.fn(),
  fetchReminders: vi.fn(),
  deleteReminder: vi.fn(),
  fetchRooms: vi.fn(),
  fetchWebhooks: vi.fn(),
  createWebhook: vi.fn(),
  updateWebhook: vi.fn(),
  deleteWebhook: vi.fn(),
  fetchCurrentUser: vi.fn(),
  logout: vi.fn(),
  AuthError: class AuthError extends Error {
    name = 'AuthError'
  },
}))

function createWrapper() {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false, gcTime: 0 },
    },
  })

  return function Wrapper({ children }: { children: ReactNode }) {
    return (
      <QueryClientProvider client={queryClient}>
        <AuthProvider>{children}</AuthProvider>
      </QueryClientProvider>
    )
  }
}

describe('React Query Hooks', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
  })

  describe('queryKeys', () => {
    it('should have unique keys for each query', () => {
      const keys = Object.values(queryKeys).filter((k) => typeof k !== 'function')
      const uniqueKeys = new Set(keys.map((k) => JSON.stringify(k)))
      expect(uniqueKeys.size).toBe(keys.length)
    })

    it('should have correct key structure', () => {
      expect(queryKeys.healthCheck).toEqual(['healthCheck'])
      expect(queryKeys.metrics).toEqual(['metrics'])
      expect(queryKeys.reminders).toEqual(['reminders'])
      expect(queryKeys.rooms).toEqual(['rooms'])
      expect(queryKeys.adminRooms).toEqual(['adminRooms'])
      expect(queryKeys.webhooks).toEqual(['webhooks'])

      // Test function-based keys
      expect(queryKeys.roomMembers('room1')).toEqual(['roomMembers', 'room1'])
      expect(queryKeys.adminRoomMembers('room2')).toEqual(['adminRoomMembers', 'room2'])
      expect(queryKeys.roomStats('room1', 30)).toEqual(['roomStats', 'room1', 30])
      expect(queryKeys.adminRoomStats('room2', 7)).toEqual(['adminRoomStats', 'room2', 7])
      expect(queryKeys.messageActivity(90)).toEqual(['messageActivity', 90])
    })
  })

  describe('useHealthCheck', () => {
    it('should fetch health data', async () => {
      const mockData = { status: 'ok', uptime: '1h30m45s' }
      vi.mocked(client.fetchHealthCheck).mockResolvedValue(mockData)

      const { result } = renderHook(() => useHealthCheck(), { wrapper: createWrapper() })

      await waitFor(() => {
        expect(result.current.isSuccess).toBe(true)
      })

      expect(result.current.data).toEqual(mockData)
      expect(client.fetchHealthCheck).toHaveBeenCalled()
    })

    it('should handle errors', async () => {
      vi.mocked(client.fetchHealthCheck).mockRejectedValue(new Error('Network error'))

      const { result } = renderHook(() => useHealthCheck(), { wrapper: createWrapper() })

      await waitFor(() => {
        expect(result.current.isError).toBe(true)
      })

      expect(result.current.error?.message).toBe('Network error')
    })
  })

  describe('useMetrics', () => {
    it('should fetch metrics data', async () => {
      const mockData = {
        memory: { resident_mb: 45.5 },
        runtime: { goroutines: 12 },
        database: { active_conns: 2, max_conns: 10, idle_conns: 8 },
        bot: { events_handled: 1234 },
      }
      vi.mocked(client.fetchMetrics).mockResolvedValue(mockData)

      const { result } = renderHook(() => useMetrics(), { wrapper: createWrapper() })

      await waitFor(() => {
        expect(result.current.isSuccess).toBe(true)
      })

      expect(result.current.data).toEqual(mockData)
    })
  })

  describe('useReminders', () => {
    it('should not fetch when not authenticated', async () => {
      const { result } = renderHook(() => useReminders(), { wrapper: createWrapper() })

      // Wait for auth to settle
      await waitFor(() => {
        expect(result.current.fetchStatus).toBe('idle')
      })

      expect(client.fetchReminders).not.toHaveBeenCalled()
    })

    it('should fetch when authenticated', async () => {
      // Setup authenticated state
      localStorage.setItem('siikabot_auth_token', 'valid-token')
      vi.mocked(client.fetchCurrentUser).mockResolvedValue({
        user_id: '@user:example.com',
        authorizations: { admin: false },
      })
      vi.mocked(client.fetchReminders).mockResolvedValue({
        reminders: [
          {
            id: 1,
            remind_time: '2026-01-30T12:00:00Z',
            room_id: '!room:example.com',
            message: 'Test',
          },
        ],
        max_reminders: 50,
      })

      const { result } = renderHook(() => useReminders(), { wrapper: createWrapper() })

      await waitFor(() => {
        expect(result.current.isSuccess).toBe(true)
      })

      expect(client.fetchReminders).toHaveBeenCalledWith('valid-token')
    })
  })

  describe('useDeleteReminder', () => {
    function renderWithList() {
      localStorage.setItem('siikabot_auth_token', 'valid-token')
      vi.mocked(client.fetchCurrentUser).mockResolvedValue({ user_id: '@alice:example.com', authorizations: { admin: false } })
      vi.mocked(client.fetchReminders).mockResolvedValue({ reminders: [], max_reminders: 50 })
      return renderHook(() => ({ list: useReminders(), mutation: useDeleteReminder() }), {
        wrapper: createWrapper(),
      })
    }

    it('should delete a reminder and refresh the list', async () => {
      vi.mocked(client.deleteReminder).mockResolvedValue(undefined)
      const { result } = renderWithList()
      await waitFor(() => expect(result.current.list.isSuccess).toBe(true))

      await result.current.mutation.mutateAsync(42)

      expect(client.deleteReminder).toHaveBeenCalledWith('valid-token', 42)
      await waitFor(() => expect(client.fetchReminders).toHaveBeenCalledTimes(2))
    })

    // A reminder that couldn't be deleted has usually gone off already, so it goes from the list
    it('should refresh the list when deleting fails', async () => {
      vi.mocked(client.deleteReminder).mockRejectedValue(new Error('The reminder has already gone off'))
      const { result } = renderWithList()
      await waitFor(() => expect(result.current.list.isSuccess).toBe(true))

      await expect(result.current.mutation.mutateAsync(42)).rejects.toThrow()

      await waitFor(() => expect(client.fetchReminders).toHaveBeenCalledTimes(2))
    })
  })

  describe('useRooms', () => {
    it('should not fetch when not authenticated', async () => {
      const { result } = renderHook(() => useRooms(), { wrapper: createWrapper() })

      await waitFor(() => {
        expect(result.current.fetchStatus).toBe('idle')
      })

      expect(client.fetchRooms).not.toHaveBeenCalled()
    })

    it('should fetch when authenticated', async () => {
      localStorage.setItem('siikabot_auth_token', 'valid-token')
      vi.mocked(client.fetchCurrentUser).mockResolvedValue({
        user_id: '@user:example.com',
        authorizations: { admin: false },
      })
      vi.mocked(client.fetchRooms).mockResolvedValue({
        rooms: [{ room_id: '!room:example.com', room_name: 'Test Room' }],
      })

      const { result } = renderHook(() => useRooms(), { wrapper: createWrapper() })

      await waitFor(() => {
        expect(result.current.isSuccess).toBe(true)
      })

      expect(client.fetchRooms).toHaveBeenCalledWith('valid-token')
    })
  })

  describe('useWebhooks', () => {
    it('should not fetch for someone who is not the admin', async () => {
      localStorage.setItem('siikabot_auth_token', 'valid-token')
      vi.mocked(client.fetchCurrentUser).mockResolvedValue({
        user_id: '@user:example.com',
        authorizations: { admin: false },
      })

      const { result } = renderHook(() => useWebhooks(), { wrapper: createWrapper() })

      await waitFor(() => {
        expect(client.fetchCurrentUser).toHaveBeenCalled()
      })
      expect(result.current.fetchStatus).toBe('idle')
      expect(client.fetchWebhooks).not.toHaveBeenCalled()
    })

    it('should fetch for the admin', async () => {
      localStorage.setItem('siikabot_auth_token', 'valid-token')
      vi.mocked(client.fetchCurrentUser).mockResolvedValue({
        user_id: '@admin:example.com',
        authorizations: { admin: true },
      })
      vi.mocked(client.fetchWebhooks).mockResolvedValue({ webhooks: [] })

      const { result } = renderHook(() => useWebhooks(), { wrapper: createWrapper() })

      await waitFor(() => {
        expect(result.current.isSuccess).toBe(true)
      })

      expect(client.fetchWebhooks).toHaveBeenCalledWith('valid-token')
    })
  })

  describe('webhook mutations', () => {
    const webhook = {
      id: 'abc',
      name: 'hermes',
      room_id: '!ops:example.com',
      bot_in_room: true,
      url: 'https://bot.example.com/hooks/message/abc',
      created_at: '2026-10-20T08:00:00Z',
      last_used_at: null,
    }

    function signInAsAdmin() {
      localStorage.setItem('siikabot_auth_token', 'valid-token')
      vi.mocked(client.fetchCurrentUser).mockResolvedValue({
        user_id: '@admin:example.com',
        authorizations: { admin: true },
      })
    }

    // The hooks are rendered together with useWebhooks, so a mutation that refreshes the list
    // shows up as a second fetch
    function renderWithList<T>(useMutationHook: () => T) {
      vi.mocked(client.fetchWebhooks).mockResolvedValue({ webhooks: [webhook] })
      return renderHook(() => ({ list: useWebhooks(), mutation: useMutationHook() }), {
        wrapper: createWrapper(),
      })
    }

    it('should create a webhook and refresh the list', async () => {
      signInAsAdmin()
      vi.mocked(client.createWebhook).mockResolvedValue({ webhook })
      const { result } = renderWithList(useCreateWebhook)
      await waitFor(() => expect(result.current.list.isSuccess).toBe(true))

      const request = { name: 'hermes', room_id: '!ops:example.com', token: 'my-own-secret-token' }
      await result.current.mutation.mutateAsync(request)

      expect(client.createWebhook).toHaveBeenCalledWith('valid-token', request)
      await waitFor(() => expect(client.fetchWebhooks).toHaveBeenCalledTimes(2))
    })

    it('should update a webhook and refresh the list', async () => {
      signInAsAdmin()
      vi.mocked(client.updateWebhook).mockResolvedValue({ webhook })
      const { result } = renderWithList(useUpdateWebhook)
      await waitFor(() => expect(result.current.list.isSuccess).toBe(true))

      await result.current.mutation.mutateAsync({ id: 'abc', changes: { name: 'iris' } })

      expect(client.updateWebhook).toHaveBeenCalledWith('valid-token', 'abc', { name: 'iris' })
      await waitFor(() => expect(client.fetchWebhooks).toHaveBeenCalledTimes(2))
    })

    it('should delete a webhook and refresh the list', async () => {
      signInAsAdmin()
      vi.mocked(client.deleteWebhook).mockResolvedValue(undefined)
      const { result } = renderWithList(useDeleteWebhook)
      await waitFor(() => expect(result.current.list.isSuccess).toBe(true))

      await result.current.mutation.mutateAsync('abc')

      expect(client.deleteWebhook).toHaveBeenCalledWith('valid-token', 'abc')
      await waitFor(() => expect(client.fetchWebhooks).toHaveBeenCalledTimes(2))
    })
  })
})
