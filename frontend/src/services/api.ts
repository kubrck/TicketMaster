/**
 * API Service - Handles all HTTP requests to the backend
 * 
 * Uses VITE_API_URL environment variable for production deployments.
 * Falls back to '/api/v1' for local development (proxied by Vite).
 */

import axios from 'axios';
import type { AxiosError, InternalAxiosRequestConfig } from 'axios';
import type { ApiError } from '@/types';

// Production calls the Render API directly. Render's Cloudflare challenges requests that
// Vercel's /api rewrite forwards (429), and direct calls give each visitor their own
// rate-limit bucket instead of sharing Vercel's IP. In dev, Vite proxies /api.
const API_BASE_URL = import.meta.env.VITE_API_URL
  || (import.meta.env.PROD ? 'https://ticketmaster-l6oa.onrender.com/api/v1' : '/api/v1');

// Vercel rewrites can't proxy WebSockets either, so production connects to Render directly.
// In dev, Vite proxies /api/ws.
export const WS_URL = import.meta.env.VITE_WS_URL
  || (import.meta.env.PROD
    ? 'wss://ticketmaster-l6oa.onrender.com/api/v1/ws'
    : `${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}/api/v1/ws`);

const api = axios.create({
  baseURL: API_BASE_URL,
  timeout: 10000,
  headers: {
    'Content-Type': 'application/json',
  },
});

/**
 * Request Interceptor - Adds JWT token to every request
 */
api.interceptors.request.use(
  (config: InternalAxiosRequestConfig) => {
    const token = localStorage.getItem('token');
    
    if (token && config.headers) {
      config.headers.Authorization = `Bearer ${token}`;
    }
    
    return config;
  }
);

/**
 * Response Interceptor - Handles auth errors and formats error messages
 */
api.interceptors.response.use(
  (response) => response,
  (error: AxiosError<ApiError>) => {
    if (error.response?.status === 401) {
      localStorage.removeItem('token');
      localStorage.removeItem('user');
      window.location.href = '/login';
    }
    
    const message = error.response?.data?.error || 
                    error.response?.data?.message || 
                    'An unexpected error occurred';
    
    // keep the status so callers can tell e.g. a 409 conflict from other failures
    return Promise.reject(Object.assign(new Error(message), { status: error.response?.status }));
  }
);

export default api;
