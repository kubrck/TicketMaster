/**
 * Razorpay checkout: loads Razorpay's script once and opens its payment popup for an order.
 * The card/UPI details go straight from the browser to Razorpay; the server then asks
 * Razorpay whether the order was paid, so nothing returned here needs to be trusted.
 */

interface RazorpayCheckout {
  open(): void;
  on(event: 'payment.failed', handler: (response: { error: { description?: string } }) => void): void;
}

declare global {
  interface Window {
    Razorpay?: new (options: Record<string, unknown>) => RazorpayCheckout;
  }
}

let script: Promise<void> | null = null;
function loadCheckout(): Promise<void> {
  script ??= new Promise((resolve, reject) => {
    const el = document.createElement('script');
    el.src = 'https://checkout.razorpay.com/v1/checkout.js';
    el.onload = () => resolve();
    el.onerror = () => {
      script = null; // let the next click try again
      reject(new Error('Could not load the payment window. Check your connection and try again.'));
    };
    document.body.appendChild(el);
  });
  return script;
}

export interface PayOrderOptions {
  keyId: string;
  orderId: string;
  amount: number; // smallest unit (paise)
  currency: string;
  description: string;
  email?: string;
  name?: string;
}

/** Resolves once the customer pays; rejects if they close the popup without paying. */
export async function payOrder(options: PayOrderOptions): Promise<void> {
  await loadCheckout();
  if (!window.Razorpay) throw new Error('The payment window failed to start.');
  const accent = getComputedStyle(document.documentElement).getPropertyValue('--accent').trim();

  return new Promise((resolve, reject) => {
    let lastFailure = '';
    const checkout = new window.Razorpay!({
      key: options.keyId,
      order_id: options.orderId,
      amount: options.amount,
      currency: options.currency,
      name: 'TicketMaster',
      description: options.description,
      prefill: { email: options.email, name: options.name },
      theme: { color: accent || undefined },
      handler: () => resolve(),
      modal: {
        // Closing the popup: the customer may have seen a failed attempt (it stays open to retry).
        ondismiss: () => reject(new Error(lastFailure || 'Payment cancelled.')),
      },
    });
    checkout.on('payment.failed', (response) => {
      lastFailure = response.error.description || 'The payment failed.';
    });
    checkout.open();
  });
}
