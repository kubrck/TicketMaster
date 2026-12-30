// Run: npm test
import assert from 'node:assert/strict';
import { test } from 'node:test';
import type { SeatsResponse } from '@/types';
import { applySeatChanges } from './seatMap.ts';

const map = {
  event_id: 'e1',
  seats: [{ id: 'a', status: 'available' }, { id: 'b', status: 'available' }],
} as SeatsResponse;
const statuses = (seatMap: SeatsResponse) => seatMap.seats.map((seat) => seat.status);

test('a recent change wins over an older map, and only for its own seat', () => {
  const changes = new Map([['a', { status: 'reserved' as const, at: 1_000 }]]);
  assert.deepEqual(statuses(applySeatChanges(map, changes, 2_000)), ['reserved', 'available']);
  assert.deepEqual(statuses(map), ['available', 'available'], 'the loaded map itself is not changed');
});

test('an old change no longer hides what the server says', () => {
  const changes = new Map([['a', { status: 'reserved' as const, at: 1_000 }]]);
  assert.deepEqual(statuses(applySeatChanges(map, changes, 60_000)), ['available', 'available']);
});
