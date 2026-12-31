// A real response of GET /api/reminders, saved by the end-to-end test TestAPIContract. tsc checks that RemindersResponse fits it,
// and the test that the API still answers in its shape. Don't edit it by hand: run the test with
// SIIKABOT_E2E_UPDATE_FIXTURES=1 to save it again.
import type { RemindersResponse } from '../types'

export const reminders: RemindersResponse = {
  "reminders": [
    {
      "id": 1,
      "remind_time": "2027-01-01T00:17:37Z",
      "room_id": "!10rJN7O_a6Q4oACM_-sk_rHmbBmlOtxgLGk0WwqXUik",
      "room_name": "Room fcd1e328",
      "message": "reminder-TestAPIContract-b2dd2edd"
    }
  ],
  "max_reminders": 50
}
