/**
 * EventDetailPage - View event details and select seats
 */

import { useEffect, useRef, useState } from 'react';
import { Link, useParams, useNavigate } from 'react-router-dom';
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query';
import { checkInWaitingRoom, getEvent, getEventSeats, leaveWaitingRoom } from '@/services/events';
import { WS_URL } from '@/services/api';
import { applySeatChanges, type SeatChange } from '@/services/seatMap';
import {
  MAX_TICKETS,
  getWaitlistStatus,
  joinWaitlist,
  leaveWaitlist,
  reserveSeats,
} from '@/services/bookings';
import { useAuth } from '@/context/AuthContext';
import { Button } from '@/components/ui';
import type { Seat, SeatsResponse, SeatStatusType, WaitingRoomStatus, WaitlistStatus } from '@/types';
import styles from './EventDetailPage.module.css';

/** Counts down someone's turn in the waiting room. The server decides when it ends; this only shows it. */
function TurnTimer({ expiresAt }: { expiresAt: string }) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 1_000);
    return () => clearInterval(timer);
  }, []);
  const left = Math.max(0, Math.floor((new Date(expiresAt).getTime() - now) / 1000));
  const ending = left < 60;

  return (
    <div className={`${styles.turnTimer} ${ending ? styles.turnEnding : ''}`}>
      <span role="timer">
        <strong>{Math.floor(left / 60)}:{String(left % 60).padStart(2, '0')}</strong> left to reserve
      </span>
      {/* Changes only once, so a screen reader says it once instead of every second */}
      <span role="status">
        {ending
          ? 'Less than a minute left. Reserve now, or you may lose your turn.'
          : 'If people are waiting when it ends, you go to the back of the line.'}
      </span>
    </div>
  );
}

export function EventDetailPage() {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const { isAuthenticated } = useAuth();
  
  const [selectedIds, setSelectedIds] = useState<string[]>([]);
  const [reservationError, setReservationError] = useState('');
  const seatChanges = useRef(new Map<string, SeatChange>()); // by seat ID

  const { data: event, isLoading: eventLoading } = useQuery({
    queryKey: ['event', id],
    queryFn: () => getEvent(id!),
    enabled: !!id,
    refetchInterval: 30000, // no live updates arrive while waiting in line
  });

  // A busy event has a waiting room. Checking in keeps your place, and tells you when it's your turn.
  const isOver = !!event && new Date(event.event_date) < new Date();
  const hasWaitingRoom = !!event && !isOver && event.waiting_room_size > 0;
  const { data: room, error: roomError } = useQuery({
    queryKey: ['waitingRoom', id],
    queryFn: async (): Promise<WaitingRoomStatus & { turnEnded: boolean }> => {
      const status = await checkInWaitingRoom(id!);
      const before = queryClient.getQueryData<WaitingRoomStatus & { turnEnded: boolean }>(['waitingRoom', id]);
      // Back in line after being inside; stays true until they are let in again
      return { ...status, turnEnded: !status.admitted && !!before && (before.admitted || before.turnEnded) };
    },
    enabled: hasWaitingRoom && isAuthenticated,
    refetchInterval: ({ state: { data } }) =>
      data?.expires_at ? Math.max(3_000, new Date(data.expires_at).getTime() - Date.now()) : 3_000,
    refetchIntervalInBackground: true, // or switching tabs would lose your place
    gcTime: 0, // an old answer says nothing about your turn now
  });
  const mayShop = !!event && !isOver && (!hasWaitingRoom || !!room?.admitted);

  const { data: seatsData, isLoading: seatsLoading } = useQuery({
    queryKey: ['seats', id],
    queryFn: async () => applySeatChanges(await getEventSeats(id!), seatChanges.current),
    enabled: mayShop, // kept current by the effect below
  });

  const { data: waitlist } = useQuery({
    queryKey: ['waitlist', id],
    queryFn: () => getWaitlistStatus(id!),
    enabled: !!id && isAuthenticated,
    refetchInterval: 30000,
  });

  // Read from the live map, so a seat someone else takes drops out of the selection
  const selectedSeats = (seatsData?.seats ?? []).filter(
    (seat) => seat.status === 'available' && selectedIds.includes(seat.id)
  );

  // Live seat map: loaded once, then the server pushes each seat that changes and only that seat
  // is updated. Loading it all again on every change would be one request per viewer per booking.
  // If the socket drops (e.g. the free server sleeps), reconnect with backoff: 1 s, 2 s, 4 s … 30 s.
  useEffect(() => {
    if (!id || !mayShop) return;
    let ws: WebSocket;
    let retryTimer: ReturnType<typeof setTimeout>;
    let catchUpTimer: ReturnType<typeof setTimeout>;
    let attempt = 0;
    let stopped = false;

    const refresh = () => {
      queryClient.invalidateQueries({ queryKey: ['seats', id] });
      queryClient.invalidateQueries({ queryKey: ['event', id] });
      queryClient.invalidateQueries({ queryKey: ['waitlist', id] });
    };
    const connect = () => {
      ws = new WebSocket(WS_URL);
      ws.onopen = () => {
        ws.send(JSON.stringify({ type: 'subscribe', event_id: id }));
        attempt = 0;
        // Changes made before we subscribed were never pushed to us. Wait until the server's
        // one-second copy of the map can't be older than the subscription, then load it again.
        catchUpTimer = setTimeout(refresh, 2_000);
      };
      ws.onmessage = ({ data }) => {
        const message = JSON.parse(data);
        if (message.type !== 'seat_update') return;
        seatChanges.current.set(message.data.seat_id, { status: message.data.status, at: Date.now() });
        queryClient.setQueryData<SeatsResponse>(['seats', id], (map) => map && applySeatChanges(map, seatChanges.current));
        // Only someone in line, or holding an offer, can be affected on the waitlist
        const line = queryClient.getQueryData<WaitlistStatus>(['waitlist', id]);
        if (line && (line.position > 0 || line.offer)) queryClient.invalidateQueries({ queryKey: ['waitlist', id] });
      };
      ws.onclose = () => {
        clearTimeout(catchUpTimer);
        if (stopped) return;
        retryTimer = setTimeout(connect, Math.min(30_000, 1000 * 2 ** attempt++));
      };
    };

    connect();
    // In case a push was lost. Not the query's refetchInterval: every update restarts that timer,
    // so on a busy event it would never fire.
    const safetyTimer = setInterval(() => {
      if (!document.hidden) queryClient.invalidateQueries({ queryKey: ['seats', id] });
    }, 30_000);
    return () => {
      stopped = true;
      clearTimeout(retryTimer);
      clearTimeout(catchUpTimer);
      clearInterval(safetyTimer);
      ws.close();
    };
  }, [id, mayShop, queryClient]);

  const reserveMutation = useMutation({
    mutationFn: async () => {
      if (selectedSeats.length === 0 || !id) throw new Error('No seat selected');
      await reserveSeats(id, selectedSeats.map((seat) => seat.seat_number));
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['seats', id] });
      navigate(`/my-bookings`);
    },
    onError: (error: Error & { status?: number }) => {
      // The seat may have just been taken, or your turn in the waiting room ended: show the current state
      queryClient.invalidateQueries({ queryKey: ['seats', id] });
      queryClient.invalidateQueries({ queryKey: ['event', id] });
      queryClient.invalidateQueries({ queryKey: ['waitingRoom', id] });
      if (error.status !== 403) setReservationError(error.message || 'Reservation failed');
    },
  });

  const waitlistMutation = useMutation({
    mutationFn: (join: boolean) => (join ? joinWaitlist(id!) : leaveWaitlist(id!)),
    onMutate: () => setReservationError(''),
    onError: (error) => setReservationError(error instanceof Error ? error.message : 'Could not update the waitlist'),
    onSettled: () => {
      queryClient.invalidateQueries({ queryKey: ['seats', id] });
      return queryClient.invalidateQueries({ queryKey: ['waitlist', id] });
    },
  });

  const leaveMutation = useMutation({
    mutationFn: () => leaveWaitingRoom(id!),
    onSuccess: () => navigate('/events'),
  });

  const formatPrice = (price: number): string => {
    return new Intl.NumberFormat('en-IN', {
      style: 'currency',
      currency: 'INR',
    }).format(price);
  };

  const getSeatColor = (status: SeatStatusType): string => {
    switch (status) {
      case 'available':
        return styles.seatAvailable;
      case 'reserved':
        return styles.seatReserved;
      case 'sold':
        return styles.seatSold;
      default:
        return '';
    }
  };

  const handleSeatClick = (seat: Seat) => {
    if (seat.status !== 'available') return;
    setReservationError('');
    const ids = selectedSeats.map((s) => s.id);
    if (ids.includes(seat.id)) {
      setSelectedIds(ids.filter((selectedId) => selectedId !== seat.id));
    } else if (ids.length < MAX_TICKETS) {
      setSelectedIds([...ids, seat.id]);
    } else {
      setReservationError(`You can choose up to ${MAX_TICKETS} seats.`);
    }
  };

  const handleReserve = () => {
    if (!isAuthenticated) {
      navigate('/login', { state: { from: `/events/${id}` } });
      return;
    }
    reserveMutation.mutate();
  };

  if (eventLoading || seatsLoading || (hasWaitingRoom && isAuthenticated && !room && !roomError)) {
    return (
      <div className={styles.container}>
        <p className={styles.status}>Loading event…</p>
      </div>
    );
  }

  if (!event) {
    return (
      <div className={styles.container}>
        <div className={styles.notFound}>
          <h1>Event not found</h1>
          <p>This event doesn’t exist or is no longer on sale.</p>
          <Button onClick={() => navigate('/events')}>Browse events</Button>
        </div>
      </div>
    );
  }

  const seats = seatsData?.seats || [];
  const byNumber = (a: string, b: string) => a.localeCompare(b, undefined, { numeric: true });
  // Seats are named like "R1-S3"; fall back to that prefix when row_number is empty
  const rowOf = (seat: Seat) => seat.row_number || seat.seat_number.split('-')[0];
  const labelOf = (seat: Seat) => {
    const row = rowOf(seat);
    return seat.seat_number.startsWith(`${row}-`)
      ? seat.seat_number.slice(row.length + 1).replace(/^S/i, '')
      : seat.seat_number;
  };

  const sections: Record<string, Record<string, Seat[]>> = {};
  for (const seat of seats) {
    const section = seat.section || 'General';
    const row = rowOf(seat);
    ((sections[section] ??= {})[row] ??= []).push(seat);
  }

  const seatsLeft = seatsData ? seats.filter((seat) => seat.status === 'available').length : event.available_seats;
  const noneAvailable = seats.length > 0 && seatsLeft === 0;
  const someHeld = seats.some((seat) => seat.status === 'reserved'); // these can still come back
  const waiting = !!waitlist && waitlist.position > 0;
  const offer = waitlist?.offer;

  const date = new Date(event.event_date);
  const dateText = date.toLocaleDateString('en-US', { weekday: 'long', month: 'long', day: 'numeric', year: 'numeric' });
  const timeText = date.toLocaleTimeString('en-US', { hour: 'numeric', minute: '2-digit' });

  return (
    <div className={styles.container}>
      <Link to="/events" className={styles.back}>← All events</Link>

      <header className={styles.eventHeader}>
        <p className={styles.eyebrow}>{dateText} · {timeText}</p>
        <h1 className={styles.eventTitle}>{event.title}</h1>
        {event.description && <p className={styles.eventDescription}>{event.description}</p>}

        <dl className={styles.facts}>
          {event.venue && (
            <div>
              <dt>Venue</dt>
              <dd>{event.venue.name}, {event.venue.city}</dd>
            </div>
          )}
          {!isOver && (
            <div>
              <dt>Seats left</dt>
              <dd>{seatsLeft} of {event.total_seats}</dd>
            </div>
          )}
          <div>
            <dt>Price</dt>
            <dd>{formatPrice(event.ticket_price)}</dd>
          </div>
        </dl>
      </header>

      {isOver ? (
        <section className={styles.waitingRoom} aria-labelledby="over-heading">
          <h2 id="over-heading" className={styles.sectionTitle}>This event is over</h2>
          <p>Its seats can no longer be reserved. Tickets you bought are still in My tickets.</p>
          <Button variant="secondary" size="lg" onClick={() => navigate('/events')}>See upcoming events</Button>
        </section>
      ) : !mayShop ? (
        <section className={styles.waitingRoom} aria-labelledby="line-heading">
          {!isAuthenticated ? (
            <>
              <h2 id="line-heading" className={styles.sectionTitle}>This event is busy</h2>
              <p>People choose their seats a few at a time. Log in to join the line.</p>
              <Button variant="secondary" size="lg" onClick={handleReserve}>Log in to join the line</Button>
            </>
          ) : (
            <>
              <h2 id="line-heading" className={styles.sectionTitle}>You’re in line</h2>
              {room?.turnEnded && (
                <p className={styles.reservationError} role="alert">
                  Your time ended, so you’re back in line. Seats you picked but didn’t reserve aren’t held.
                </p>
              )}
              {room ? (
                <p className={styles.place} role="status">
                  <strong>{room.position}</strong> of {room.length}
                </p>
              ) : (
                <p role="alert">Couldn’t join the line. Trying again…</p>
              )}
              <p>
                {event.waiting_room_size === 1 ? 'One person chooses' : `Up to ${event.waiting_room_size} people choose`} their
                seats at a time. Keep this page open: the seat map appears when it’s your turn.
              </p>
              {event.available_seats === 0 && <p>Every seat is held or sold right now. Held seats can still come back.</p>}
              <Button variant="ghost" onClick={() => leaveMutation.mutate()} isLoading={leaveMutation.isPending}>
                Leave the line
              </Button>
            </>
          )}
        </section>
      ) : (
      <>
      {room?.expires_at && <TurnTimer expiresAt={room.expires_at} />}
      <div className={styles.content}>
        <section className={styles.seatSelection} aria-labelledby="seat-heading">
          <div className={styles.seatHead}>
            <h2 id="seat-heading" className={styles.sectionTitle}>Choose your seats</h2>
            <ul className={styles.legend}>
              <li><span className={`${styles.legendSwatch} ${styles.seatAvailable}`} />Available</li>
              <li><span className={`${styles.legendSwatch} ${styles.seatSelected}`} />Selected</li>
              <li><span className={`${styles.legendSwatch} ${styles.seatReserved}`} />Held</li>
              <li><span className={`${styles.legendSwatch} ${styles.seatSold}`} />Sold</li>
            </ul>
          </div>

          <div className={styles.map}>
            <div className={styles.stage}><span>Stage</span></div>

            {Object.entries(sections).map(([section, rows]) => (
              <div key={section} className={styles.seatSection}>
                <h3 className={styles.sectionName}>{section}</h3>
                {Object.keys(rows).sort(byNumber).map((row) => (
                  <div key={row} className={styles.seatRow}>
                    <span className={styles.rowLabel}>{row}</span>
                    <div className={styles.seatGrid}>
                      {rows[row]
                        .sort((a, b) => byNumber(a.seat_number, b.seat_number))
                        .map((seat) => {
                          const selected = selectedSeats.includes(seat);
                          return (
                            <button
                              key={seat.id}
                              type="button"
                              className={`${styles.seat} ${getSeatColor(seat.status)} ${selected ? styles.seatSelected : ''}`}
                              onClick={() => handleSeatClick(seat)}
                              disabled={seat.status !== 'available'}
                              aria-pressed={selected}
                              aria-label={`Seat ${seat.seat_number}, ${seat.status}`}
                              title={`Seat ${seat.seat_number}`}
                            >
                              {labelOf(seat)}
                            </button>
                          );
                        })}
                    </div>
                    <span className={styles.rowLabel}>{row}</span>
                  </div>
                ))}
              </div>
            ))}
          </div>
        </section>

        <aside className={styles.sidebar}>
          <div className={styles.summary}>
            <div className={styles.summaryMain}>
              <p className={styles.summaryLabel}>{selectedSeats.length > 1 ? 'Your tickets' : 'Your ticket'}</p>
              <h2 className={styles.summaryTitle}>{event.title}</h2>
              <dl className={styles.summaryList}>
                <div className={styles.summaryItem}>
                  <dt>Date</dt>
                  <dd>{date.toLocaleDateString('en-US', { weekday: 'short', month: 'short', day: 'numeric' })}</dd>
                </div>
                <div className={styles.summaryItem}>
                  <dt>Time</dt>
                  <dd>{timeText}</dd>
                </div>
                <div className={styles.summaryItem}>
                  <dt>{selectedSeats.length > 1 ? 'Seats' : 'Seat'}</dt>
                  <dd className={selectedSeats.length > 0 ? styles.summarySeat : styles.summaryEmpty}>
                    {selectedSeats.map((seat) => seat.seat_number).sort(byNumber).join(', ') || 'Not chosen'}
                  </dd>
                </div>
                {selectedSeats.length > 0 && (
                  <div className={styles.summaryItem}>
                    <dt>Section</dt>
                    <dd>{[...new Set(selectedSeats.map((seat) => seat.section || 'General'))].join(', ')}</dd>
                  </div>
                )}
              </dl>
            </div>

            <div className={styles.summaryStub}>
              <div className={styles.totalRow}>
                <span>{selectedSeats.length > 1 ? `Total · ${selectedSeats.length} tickets` : 'Total'}</span>
                <span className={styles.totalPrice}>
                  {formatPrice(event.ticket_price * selectedSeats.length)}
                </span>
              </div>

              {reservationError && (
                <p className={styles.reservationError} role="alert">{reservationError}</p>
              )}

              <p className={styles.waitlistNote} role="status">
                {offer
                  ? `Seat ${offer.seat_number} came back and is yours until ${new Date(offer.expires_at).toLocaleTimeString('en-US', { hour: 'numeric', minute: '2-digit' })}.`
                  : waiting && `You’re number ${waitlist.position} of ${waitlist.length} on the waitlist.`}
              </p>

              {offer && selectedSeats.length === 0 ? (
                <Button variant="secondary" size="lg" className={styles.reserveButton} onClick={() => navigate('/my-bookings')}>
                  Pay for seat {offer.seat_number}
                </Button>
              ) : isAuthenticated && noneAvailable ? (
                <Button
                  variant="secondary"
                  size="lg"
                  className={styles.reserveButton}
                  onClick={() => waitlistMutation.mutate(!waiting)}
                  disabled={(!waiting && !someHeld) || waitlistMutation.isPending}
                  isLoading={waitlistMutation.isPending}
                >
                  {waiting ? 'Leave the waitlist' : someHeld ? 'Join the waitlist' : 'Sold out'}
                </Button>
              ) : (
                <Button
                  variant="secondary"
                  size="lg"
                  className={styles.reserveButton}
                  onClick={handleReserve}
                  disabled={(isAuthenticated && selectedSeats.length === 0) || reserveMutation.isPending}
                  isLoading={reserveMutation.isPending}
                >
                  {!isAuthenticated
                    ? 'Log in to reserve'
                    : selectedSeats.length > 1
                      ? `Reserve ${selectedSeats.length} seats`
                      : selectedSeats.length === 1
                        ? 'Reserve this seat'
                        : 'Choose a seat first'}
                </Button>
              )}
              <p className={styles.holdNote}>
                {!noneAvailable || offer
                  ? `Up to ${MAX_TICKETS} per person. Held for 10 minutes once reserved.`
                  : someHeld
                    ? 'Some seats are held but not paid for. If one comes back, the next person in line gets 10 minutes to pay.'
                    : 'Every seat has been paid for.'}
              </p>
            </div>
          </div>
        </aside>
      </div>
      </>
      )}
    </div>
  );
}
