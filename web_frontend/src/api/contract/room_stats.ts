// A real response of GET /api/rooms/:roomId/stats, saved by the end-to-end test TestAPIContract. tsc checks that RoomStatsResponse fits it,
// and the test that the API still answers in its shape. Don't edit it by hand: run the test with
// SIIKABOT_E2E_UPDATE_FIXTURES=1 to save it again.
import type { RoomStatsResponse } from '../types'

export const roomStats: RoomStatsResponse = {
  "room_id": "!9Tlqy4Wrt3nPnxQofCkeftO6H8KqCmTwBXP7i4TaCug",
  "activity": {
    "days": 30,
    "from": "2026-12-31",
    "to": "2026-12-31",
    "first_day": "2026-12-31",
    "messages": 8,
    "words": 33,
    "characters": 213,
    "busiest": {
      "date": "2026-12-31",
      "messages": 8,
      "words": 33
    },
    "daily": [
      {
        "date": "2026-12-31",
        "messages": 8,
        "words": 33
      }
    ]
  },
  "details": {
    "first_day": "2026-12-31",
    "from": "2026-12-31",
    "messages": 8,
    "people_count": 3,
    "sent": {
      "conversations": 0,
      "replies": 1,
      "thread_messages": 0,
      "links": 1,
      "questions": 1,
      "emoji": 0,
      "emotes": 0,
      "images": 0,
      "videos": 0,
      "audio": 0,
      "files": 0,
      "stickers": 0,
      "reactions": 1,
      "edits": 0,
      "bot_messages": 2
    },
    "bot_reactions": 0,
    "hours": [
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      8,
      0
    ],
    "top": [
      {
        "user_id": "@alice1:localhost",
        "display_name": "alice1",
        "in_room": true,
        "rank": 1,
        "messages": 5,
        "words": 19,
        "share": 0.625,
        "active_days": 1,
        "longest_streak": 1
      },
      {
        "user_id": "@bob2:localhost",
        "display_name": "bob2",
        "in_room": true,
        "rank": 2,
        "messages": 2,
        "words": 10,
        "share": 0.25,
        "active_days": 1,
        "longest_streak": 1
      },
      {
        "user_id": "@carol3:localhost",
        "display_name": "carol3",
        "in_room": true,
        "rank": 3,
        "messages": 1,
        "words": 4,
        "share": 0.125,
        "active_days": 1,
        "longest_streak": 1
      }
    ],
    "me": {
      "user_id": "@alice1:localhost",
      "display_name": "alice1",
      "in_room": true,
      "rank": 1,
      "messages": 5,
      "words": 19,
      "share": 0.625,
      "active_days": 1,
      "longest_streak": 1
    },
    "leaders": [
      {
        "kind": "replies",
        "user_id": "@alice1:localhost",
        "display_name": "alice1",
        "in_room": true,
        "count": 1,
        "tied": 0
      },
      {
        "kind": "replies_received",
        "user_id": "@bob2:localhost",
        "display_name": "bob2",
        "in_room": true,
        "count": 1,
        "tied": 0
      },
      {
        "kind": "longest_message",
        "user_id": "@alice1:localhost",
        "display_name": "alice1",
        "in_room": true,
        "count": 44,
        "tied": 0
      },
      {
        "kind": "questions",
        "user_id": "@alice1:localhost",
        "display_name": "alice1",
        "in_room": true,
        "count": 1,
        "tied": 0
      },
      {
        "kind": "links",
        "user_id": "@alice1:localhost",
        "display_name": "alice1",
        "in_room": true,
        "count": 1,
        "tied": 0
      },
      {
        "kind": "reactions",
        "user_id": "@alice1:localhost",
        "display_name": "alice1",
        "in_room": true,
        "count": 1,
        "tied": 0
      },
      {
        "kind": "reactions_received",
        "user_id": "@bob2:localhost",
        "display_name": "bob2",
        "in_room": true,
        "count": 1,
        "tied": 0
      },
      {
        "kind": "bot_messages",
        "user_id": "@alice1:localhost",
        "display_name": "alice1",
        "in_room": true,
        "count": 2,
        "tied": 0
      }
    ]
  },
  "people": {
    "counted_since": "2026-12-31T22:00:20.372665+02:00",
    "people_count": 3,
    "messages": 8,
    "words": 33,
    "characters": 213,
    "top": [
      {
        "user_id": "@alice1:localhost",
        "display_name": "alice1",
        "in_room": true,
        "rank": 1,
        "messages": 5,
        "words": 19,
        "share": 0.625,
        "last_message": "2026-12-31T22:00:20.84757+02:00"
      },
      {
        "user_id": "@bob2:localhost",
        "display_name": "bob2",
        "in_room": true,
        "rank": 2,
        "messages": 2,
        "words": 10,
        "share": 0.25,
        "last_message": "2026-12-31T22:00:20.404795+02:00"
      },
      {
        "user_id": "@carol3:localhost",
        "display_name": "carol3",
        "in_room": true,
        "rank": 3,
        "messages": 1,
        "words": 4,
        "share": 0.125,
        "last_message": "2026-12-31T22:00:20.453779+02:00"
      }
    ],
    "me": {
      "user_id": "@alice1:localhost",
      "display_name": "alice1",
      "in_room": true,
      "rank": 1,
      "messages": 5,
      "words": 19,
      "share": 0.625,
      "last_message": "2026-12-31T22:00:20.84757+02:00"
    }
  }
}
