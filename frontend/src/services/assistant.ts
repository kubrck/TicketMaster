/**
 * Assistant Service - The booking assistant's chat
 */

import api from './api';
import type { AssistantMessage, AssistantReply } from '@/types';

/** Longest question the server accepts. */
export const MAX_QUESTION_LENGTH = 500;

/** Ask the last message. The server keeps no chat, so the recent part of it goes along each time. */
export async function askAssistant(messages: AssistantMessage[]): Promise<AssistantReply> {
  const response = await api.post<AssistantReply>('/assistant/chat', {
    messages: messages.slice(-10).map(({ role, text }) => ({ role, text: text.slice(0, 2000) })),
    time_zone: Intl.DateTimeFormat().resolvedOptions().timeZone,
  }, { timeout: 15_000 }); // the server gives the AI 12 s, longer than other requests may take
  return response.data;
}
