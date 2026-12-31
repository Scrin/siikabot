// A real response of GET /api/memories, saved by the end-to-end test TestAPIContract. tsc checks that MemoriesResponse fits it,
// and the test that the API still answers in its shape. Don't edit it by hand: run the test with
// SIIKABOT_E2E_UPDATE_FIXTURES=1 to save it again.
import type { MemoriesResponse } from '../types'

export const memories: MemoriesResponse = {
  "memories": [
    {
      "id": 3,
      "memory": "noticed-TestAPIContract-19ac7ddd",
      "source": "noticed",
      "room_id": "!xYnnQJhmXzTt78700t8Siyja1qqKkQB-I5A-0oHan3c",
      "room_name": "Room 642da561",
      "created_at": "2026-12-31T16:28:59Z",
      "updated_at": "2026-12-31T16:28:59Z"
    },
    {
      "id": 2,
      "memory": "dm-memory-TestAPIContract-648c7d6b",
      "source": "requested",
      "room_id": null,
      "created_at": "2026-12-31T16:28:59Z",
      "updated_at": "2026-12-31T16:28:59Z"
    },
    {
      "id": 1,
      "memory": "memory-TestAPIContract-bcf6a8f8",
      "source": "requested",
      "room_id": "!xYnnQJhmXzTt78700t8Siyja1qqKkQB-I5A-0oHan3c",
      "room_name": "Room 642da561",
      "created_at": "2026-12-31T16:28:57Z",
      "updated_at": "2026-12-31T16:28:57Z"
    }
  ]
}
