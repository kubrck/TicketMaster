/**
 * TypeScript Types for the TicketMaster API
 * 
 * Types define the "shape" of data. TypeScript checks that your code
 * uses data correctly at compile time, catching bugs early.
 * 
 * Example: If you try to access `user.nam` (typo), TypeScript will error
 */

// User represents an authenticated user
export interface User {
  id: string;
  email: string;
  full_name: string;
  role: 'user' | 'admin';  // Union type - can only be these two values
  created_at: string;
  updated_at: string;
}

// AuthResponse is what we get back from login/register
export interface AuthResponse {
  user: User;
  token: string;
}

// LoginRequest is what we send to login
export interface LoginRequest {
  email: string;
  password: string;
}

// RegisterRequest is what we send to register
export interface RegisterRequest {
  email: string;
  password: string;
  full_name: string;
}

// Venue represents an event location
export interface Venue {
  id: string;
  name: string;
  address: string;
  city?: string;  // not returned by the API
  capacity: number;
  created_at: string;
}

// Event represents a ticketed event
export interface Event {
  id: string;
  title: string;
  description: string;
  venue_id: string;
  venue?: Venue;  // Optional - may be included in response
  event_date: string;
  ticket_price: number;
  total_seats: number;
  available_seats: number;
  waiting_room_size: number; // people who may shop at once; 0 = no waiting room
  created_at: string;
  updated_at: string;
}

// Seat status enum - using const assertion for type safety
export const SeatStatus = {
  AVAILABLE: 'available',
  RESERVED: 'reserved',
  SOLD: 'sold',
} as const;

// Create a type from the enum values
export type SeatStatusType = typeof SeatStatus[keyof typeof SeatStatus];

// Seat represents a seat in an event
export interface Seat {
  id: string;
  event_id: string;
  seat_number: string;
  row_number: string;
  section: string;
  status: SeatStatusType;
  reserved_at?: string;
  reserved_until?: string;
  created_at: string;
}

// SeatsResponse is what we get from the seats endpoint
export interface SeatsResponse {
  event_id: string;
  seats: Seat[];
  summary: {
    total: number;
    available: number;
    reserved: number;
    sold: number;
  };
}

// Booking status
export const BookingStatus = {
  RESERVED: 'reserved',
  PURCHASED: 'purchased',
  CANCELLED: 'cancelled',
  EXPIRED: 'expired',
} as const;

export type BookingStatusType = typeof BookingStatus[keyof typeof BookingStatus];

// Booking represents a ticket booking
export interface Booking {
  id: string;
  group_id?: string; // shared by seats reserved together: paid and released as one
  user_id: string;
  event_id: string;
  seat_id: string;
  status: BookingStatusType;
  total_amount: number;
  reserved_at: string;
  expires_at: string;
  purchased_at?: string;
  created_at: string;
  updated_at: string;
  // Flat details sent by GET /bookings/my-bookings (BookingWithDetails)
  event_title?: string;
  event_date?: string;
  seat_number?: string;
  venue_name?: string;
}

// ReserveResponse: 202 { job_id } when the queue is on, else 201 with a booking per seat
export type ReserveResponse = { job_id: string; message: string } | { bookings: Booking[] };

// A user's place on an event's waitlist (position 0 = not in line), and the seat offered to them
export interface WaitlistStatus {
  position: number;
  length: number;
  offer: { seat_number: string; expires_at: string } | null;
}

// A user's place in the line for a busy event (position 0 = let in), and when their turn ends
export interface WaitingRoomStatus {
  admitted: boolean;
  expires_at: string | null;
  position: number;
  length: number;
}

// JobStatus is what we get when checking async job status
export interface JobStatus {
  job_id: string;
  status: 'pending' | 'retrying' | 'completed' | 'failed' | 'dead_lettered';
  booking_id?: string;
  error?: string;
  created_at: string;
  updated_at: string;
}

// PurchaseRequest is what we send to complete a purchase
export interface PurchaseRequest {
  booking_id: string;
  payment_method: string;
}

// StartPaymentResponse: the Razorpay order to pay, or simulated when payments are off
export type StartPaymentResponse =
  | { simulated: true }
  | { simulated?: false; order_id: string; key_id: string; status: string; amount: number; currency: string };

// One line of the chat with the booking assistant
export interface AssistantMessage {
  role: 'user' | 'assistant';
  text: string;
}

// Places to sit that the assistant found. Nothing is held until the fan clicks.
export interface SeatCard {
  event_id: string;
  event_title: string;
  event_date: string;
  has_waiting_room: boolean; // then seats can only be held from the event page
  options: { seat_numbers: string[]; total_price: number }[];
}

export interface AssistantReply {
  text: string;
  cards: SeatCard[];
}

// API Error response
export interface ApiError {
  error: string;
  message?: string;
}
