import { skipToken, useQuery } from '@tanstack/react-query';

import { HttpUtil } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';
import { keys } from '@/api/queryKeys';
import { ClientEmailSuggestionsSchema } from '@/generated/zod';

const suggestionsSchema = ClientEmailSuggestionsSchema.extend({
  emails: ClientEmailSuggestionsSchema.shape.emails.max(50),
});

function waitForTyping(signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    signal.throwIfAborted();
    function cancel() {
      clearTimeout(timer);
      reject(signal.reason);
    }
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', cancel);
      resolve();
    }, 250);
    signal.addEventListener('abort', cancel, { once: true });
  });
}

async function fetchClientOptions(search: string, signal: AbortSignal): Promise<string[]> {
  if (search) await waitForTyping(signal);
  const msg = await HttpUtil.get(
    '/panel/api/clients/userSuggestions',
    { search },
    { signal, silent: true },
  );
  if (!msg.success || msg.obj == null)
    throw new Error(msg.msg || 'Failed to load user suggestions');
  return (
    parseMsg(msg, suggestionsSchema, 'clients/userSuggestions', { strict: true }).obj?.emails ?? []
  );
}

export function useClientOptions(search: string | null) {
  return useQuery({
    queryKey: keys.clients.userSuggestions(search),
    queryFn: search === null ? skipToken : ({ signal }) => fetchClientOptions(search, signal),
    staleTime: 30_000,
    gcTime: 60_000,
    retry: false,
  });
}
