/**
 * Bookings Service - Handles booking-related API calls
 */

import api from './api';
import type { 
  Booking, 
  ReserveResponse, 
  JobStatus,
  PurchaseRequest,
  StartPaymentResponse,
  WaitlistStatus,
} from '@/types';

/** Most seats one account can hold or buy per event; the server enforces it (MaxTicketsPerUser). */
export const MAX_TICKETS = 10;

/**
 * Reserve one or more seats together: all of them or none. They are then paid as one.
 * With the Kafka queue on, the server answers 202 with a job, so this waits for the job before resolving.
 */
export async function reserveSeats(eventId: string, seatNumbers: string[]): Promise<void> {
  const { data } = await api.post<ReserveResponse>('/bookings/reserve', { event_id: eventId, seat_numbers: seatNumbers });
  if ('job_id' in data) {
    const job = await waitForJobCompletion(data.job_id);
    if (job.status !== 'completed') throw new Error(job.error || 'Reservation failed');
  }
}

/** Your place in line for a full event, and the seat held for you if one came back. */
export async function getWaitlistStatus(eventId: string): Promise<WaitlistStatus> {
  return (await api.get<WaitlistStatus>(`/events/${eventId}/waitlist`)).data;
}

export async function joinWaitlist(eventId: string): Promise<void> {
  await api.post(`/events/${eventId}/waitlist`);
}

export async function leaveWaitlist(eventId: string): Promise<void> {
  await api.delete(`/events/${eventId}/waitlist`);
}

/**
 * Check the status of a reservation job
 */
export async function getJobStatus(jobId: string): Promise<JobStatus> {
  const response = await api.get<JobStatus>(`/bookings/job/${jobId}`);
  return response.data;
}

/**
 * Get all bookings for the current user
 */
export async function getMyBookings(): Promise<Booking[]> {
  const response = await api.get<Booking[] | { bookings: Booking[] }>('/bookings/my-bookings');
  // Handle both array and object responses
  const data = response.data;
  if (Array.isArray(data)) {
    return data;
  }
  if (data && 'bookings' in data) {
    return data.bookings;
  }
  return [];
}

/**
 * Get a single booking by ID
 */
export async function getBooking(id: string): Promise<Booking> {
  const response = await api.get<Booking>(`/bookings/${id}`);
  return response.data;
}

/**
 * Start paying for a held seat: the Razorpay order to pay, or simulated=true when the server
 * has no Razorpay keys (then purchaseBooking alone completes it).
 */
export async function startPayment(bookingId: string): Promise<StartPaymentResponse> {
  const response = await api.post<StartPaymentResponse>(`/bookings/${bookingId}/payment`);
  return response.data;
}

/**
 * Record the purchase of a booking and the seats reserved with it (after Razorpay took the payment). With the Kafka queue on,
 * the server answers 202 with a job, so this waits for the job before resolving.
 * attemptKey: one per payment attempt, so a double submit replays the first response but a
 * new attempt after a failure is processed afresh (the server scopes keys to the user).
 */
export async function purchaseBooking(data: PurchaseRequest, attemptKey: string): Promise<void> {
  const response = await api.post<Booking | { job_id: string }>('/bookings/purchase', data, {
    headers: { 'Idempotency-Key': attemptKey },
  });
  if (response.status === 202 && 'job_id' in response.data) {
    const job = await waitForJobCompletion(response.data.job_id);
    if (job.status !== 'completed') throw new Error(job.error || 'The purchase could not be completed.');
  }
}

/**
 * Cancel a booking and the seats reserved with it
 */
export async function cancelBooking(id: string): Promise<void> {
  await api.delete(`/bookings/${id}`);
}

/**
 * Poll job status until completion or timeout
 */
export async function waitForJobCompletion(
  jobId: string, 
  maxAttempts: number = 10,
  intervalMs: number = 1000
): Promise<JobStatus> {
  let attempts = 0;
  
  while (attempts < maxAttempts) {
    const status = await getJobStatus(jobId);
    
    if (status.status === 'completed' || status.status === 'failed' || status.status === 'dead_lettered') {
      return status;
    }
    
    attempts++;
    await new Promise(resolve => setTimeout(resolve, intervalMs));
  }
  
  throw new Error('Job timed out');
}
