/**
 * Assistant - the booking assistant's chat, opened from a button in the header of every page.
 *
 * The AI only suggests. Seats are held by the fan's click on a card, through the same request the
 * seat map uses.
 */

import { useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { Link, useLocation, useNavigate } from 'react-router-dom';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { MessageCircle, Send, X } from 'lucide-react';
import { useAuth } from '@/context/AuthContext';
import { Button } from '@/components/ui';
import { askAssistant, MAX_QUESTION_LENGTH } from '@/services/assistant';
import { reserveSeats } from '@/services/bookings';
import type { AssistantMessage, SeatCard } from '@/types';
import styles from './Assistant.module.css';

const EXAMPLES = [
  'What’s on this month?',
  'Find 3 seats together near the front for the next show',
  'How long do I have to pay for my seats?',
];

const price = new Intl.NumberFormat('en-IN', { style: 'currency', currency: 'INR' });

/** "Row 1, seats 4–6" from R1-S4, R1-S5, R1-S6: the server only offers neighbours. */
function seatLabel(seats: string[]): string {
  const [row, first] = seats[0].slice(1).split('-S');
  const last = seats[seats.length - 1].split('-S')[1];
  return `Row ${row}, ${first === last ? `seat ${first}` : `seats ${first}–${last}`}`;
}

export function Assistant() {
  const { isAuthenticated } = useAuth();
  const navigate = useNavigate();
  const { pathname } = useLocation();
  const [isOpen, setIsOpen] = useState(false);
  const [question, setQuestion] = useState('');
  const [chat, setChat] = useState<(AssistantMessage & { cards?: SeatCard[] })[]>([]);
  const launcher = useRef<HTMLButtonElement>(null);
  const end = useRef<HTMLDivElement>(null);

  const ask = useMutation({
    mutationFn: (text: string) => askAssistant([...chat, { role: 'user', text }]),
    onMutate: () => setQuestion(''),
    onSuccess: (reply, text) => setChat((lines) => [
      ...lines,
      { role: 'user', text },
      { role: 'assistant', text: reply.text, cards: reply.cards },
    ]),
    onError: (_error, text) => setQuestion(text), // so it can be sent again
  });
  const tooMany = (ask.error as (Error & { status?: number }) | null)?.status === 429;

  useEffect(() => {
    end.current?.scrollIntoView({ block: 'nearest' });
  }, [chat, isOpen, ask.status]);

  const send = (text: string) => {
    if (text.trim() && !ask.isPending) ask.mutate(text.trim());
  };
  const handleSubmit = (event: FormEvent) => {
    event.preventDefault();
    send(question);
  };
  const close = () => {
    setIsOpen(false);
    launcher.current?.focus();
  };

  return (
    <div onKeyDown={(e) => { if (e.key === 'Escape' && isOpen) close(); }}>
      <button
        ref={launcher}
        type="button"
        className={styles.launcher}
        onClick={() => setIsOpen(!isOpen)}
        aria-expanded={isOpen}
        aria-controls="assistant-panel"
      >
        {isOpen ? <X aria-hidden="true" /> : <MessageCircle aria-hidden="true" />}
        <span className={styles.launcherText}>{isOpen ? 'Close chat' : 'Ask for seats'}</span>
      </button>

      {isOpen && (
        <section id="assistant-panel" className={styles.panel} aria-label="Booking assistant">
          <header className={styles.panelHeader}>
            <h2 className={styles.title}>Booking assistant</h2>
            <p className={styles.subtitle}>AI can make mistakes. Only your click holds a seat.</p>
          </header>

          {!isAuthenticated ? (
            <div className={styles.signedOut}>
              <p>Log in to find seats together or check your bookings.</p>
              <Button onClick={() => navigate('/login', { state: { from: pathname } })}>Log in</Button>
            </div>
          ) : (
            <>
              <div className={styles.chat} role="log" aria-label="Chat">
                {chat.length === 0 && !ask.isPending && (
                  <div className={styles.examples}>
                    <p>Ask in your own words, for example:</p>
                    {EXAMPLES.map((example) => (
                      <button key={example} type="button" className={styles.example} onClick={() => send(example)}>
                        {example}
                      </button>
                    ))}
                  </div>
                )}

                {chat.map((line, i) => (
                  <div key={i} className={line.role === 'user' ? styles.fromFan : styles.fromAssistant}>
                    <p className={styles.text}>
                      <span className="sr-only">{line.role === 'user' ? 'You: ' : 'Assistant: '}</span>
                      {line.text}
                    </p>
                    {line.cards?.map((card, j) => <SeatOptions key={j} card={card} />)}
                  </div>
                ))}

                {ask.isPending && (
                  <>
                    <div className={styles.fromFan}><p className={styles.text}>{ask.variables}</p></div>
                    <p className={styles.thinking}>Checking live seats and bookings…</p>
                  </>
                )}

                {ask.isError && (
                  <p className={styles.error} role="alert">
                    {tooMany
                      ? 'That’s a lot of questions. Wait a minute, then try again, or '
                      : 'The assistant can’t answer right now. Try again, or '}
                    <Link to="/events">browse all events</Link>.
                  </p>
                )}
                <div ref={end} />
              </div>

              <p className={styles.notice}>
                To answer, Google’s AI reads your messages and bookings. Google may use them to improve its products.
              </p>
              <form className={styles.form} onSubmit={handleSubmit}>
                <input
                  className={styles.input}
                  value={question}
                  onChange={(e) => setQuestion(e.target.value)}
                  maxLength={MAX_QUESTION_LENGTH}
                  placeholder="Ask about events or seats"
                  aria-label="Your question"
                  autoComplete="off"
                  autoFocus
                />
                <button type="submit" className={styles.send} aria-label="Send" disabled={ask.isPending || !question.trim()}>
                  <Send aria-hidden="true" />
                </button>
              </form>
            </>
          )}
        </section>
      )}
    </div>
  );
}

function SeatOptions({ card }: { card: SeatCard }) {
  const queryClient = useQueryClient();
  const hold = useMutation({
    mutationFn: (seats: string[]) => reserveSeats(card.event_id, seats),
    onSettled: () => {
      queryClient.invalidateQueries({ queryKey: ['seats', card.event_id] });
      queryClient.invalidateQueries({ queryKey: ['myBookings'] });
    },
  });
  const when = new Date(card.event_date).toLocaleString('en-US', {
    weekday: 'short', month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit',
  });

  return (
    <div className={styles.card}>
      <div className={styles.cardHeader}>
        <strong>{card.event_title}</strong>
        <span>{when}</span>
      </div>

      {hold.isSuccess ? (
        <p className={styles.held} role="status">
          {seatLabel(hold.variables)} held for you. <Link to="/my-bookings">Pay in My tickets</Link>
        </p>
      ) : (
        <ul className={styles.options}>
          {card.options.map(({ seat_numbers: seats, total_price: total }) => (
            <li key={seats[0]} className={styles.option}>
              <span>
                <span className={styles.seats}>{seatLabel(seats)}</span>
                <span className={styles.total}>{price.format(total)}</span>
              </span>
              {!card.has_waiting_room && (
                <Button
                  size="sm"
                  onClick={() => hold.mutate(seats)}
                  disabled={hold.isPending}
                  isLoading={hold.isPending && hold.variables === seats}
                  aria-label={`Hold ${seatLabel(seats)}`}
                >
                  Hold seats
                </Button>
              )}
            </li>
          ))}
        </ul>
      )}

      {hold.isError && <p className={styles.error} role="alert">{hold.error.message}</p>}
      <Link to={`/events/${card.event_id}`} className={styles.map}>
        {card.has_waiting_room ? 'Join the line' : 'View map'}
      </Link>
    </div>
  );
}
