import type { SeatsResponse, SeatStatusType } from '@/types';

/** A seat change heard over the WebSocket, and when we heard it. */
export interface SeatChange {
  status: SeatStatusType;
  at: number;
}

// A loaded seat map can be older than a change we already heard: the server keeps a copy for a
// second, and the replica behind it can lag. So recent changes go back on top of every load.
const KEEP_CHANGES_MS = 5_000;

/** The seat map with the changes of the last few seconds applied. */
export function applySeatChanges(
  map: SeatsResponse,
  changes: ReadonlyMap<string, SeatChange>,
  now = Date.now()
): SeatsResponse {
  return {
    ...map,
    seats: map.seats.map((seat) => {
      const change = changes.get(seat.id);
      return change && now - change.at < KEEP_CHANGES_MS ? { ...seat, status: change.status } : seat;
    }),
  };
}
