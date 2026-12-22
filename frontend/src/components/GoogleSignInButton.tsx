/**
 * "Sign in with Google" button (Google Identity Services). Google gives the browser an ID token,
 * which the API verifies before signing the user in. Renders nothing without VITE_GOOGLE_CLIENT_ID.
 */

import { useEffect, useRef, useState } from 'react';
import styles from './GoogleSignInButton.module.css';

interface GoogleId {
  initialize(options: { client_id: string; callback: (response: { credential: string }) => void }): void;
  renderButton(parent: HTMLElement, options: Record<string, unknown>): void;
}

declare global {
  interface Window {
    google?: { accounts: { id: GoogleId } };
  }
}

const CLIENT_ID = import.meta.env.VITE_GOOGLE_CLIENT_ID as string | undefined;

let script: Promise<void> | null = null;
function loadGoogle(): Promise<void> {
  script ??= new Promise((resolve, reject) => {
    const el = document.createElement('script');
    el.src = 'https://accounts.google.com/gsi/client';
    el.onload = () => resolve();
    el.onerror = () => {
      script = null; // let a later visit try again
      reject(new Error('Could not load Google sign-in.'));
    };
    document.body.appendChild(el);
  });
  return script;
}

interface Props {
  text: 'signin_with' | 'signup_with';
  onCredential: (credential: string) => void;
  onError: (message: string) => void;
}

export function GoogleSignInButton({ text, onCredential, onError }: Props) {
  const ref = useRef<HTMLDivElement>(null);
  const [ready, setReady] = useState(false);
  // Google keeps the first callback it is given, so route it through a ref to always call the latest props.
  const handlers = useRef({ onCredential, onError });
  useEffect(() => {
    handlers.current = { onCredential, onError };
  });

  useEffect(() => {
    if (!CLIENT_ID) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout>;
    loadGoogle()
      .then(() => {
        if (cancelled || !ref.current || !window.google) return;
        window.google.accounts.id.initialize({
          client_id: CLIENT_ID,
          callback: ({ credential }) => handlers.current.onCredential(credential),
        });
        window.google.accounts.id.renderButton(ref.current, {
          text,
          theme: 'outline', // white: fits both of our themes, so switching needs no redraw
          logo_alignment: 'center',
          size: 'large',
          shape: 'rectangular',
          width: ref.current.offsetWidth || 320,
        });
        // Google draws the button before its styles arrive, as a giant logo: stay hidden until it
        // has the size of a button, but for 3 s at most.
        const giveUp = Date.now() + 3000;
        const showWhenDrawn = () => {
          const height = (ref.current?.firstElementChild as HTMLElement | null)?.offsetHeight ?? 0;
          if ((height > 0 && height <= 44) || Date.now() > giveUp) setReady(true);
          else timer = setTimeout(showWhenDrawn, 50);
        };
        showWhenDrawn();
      })
      .catch((err: Error) => handlers.current.onError(err.message));
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [text]);

  if (!CLIENT_ID) return null;
  return (
    <>
      <div className={styles.divider}><span>or</span></div>
      <div ref={ref} className={`${styles.button} ${ready ? styles.ready : ''}`} />
    </>
  );
}
