import type { ComponentType } from 'react';
import { act } from '@testing-library/react';

type Handlers = Record<string, (payload: unknown) => void>;

export const live = {
  isMobile: false,
  renders: {} as Record<string, number>,
  handlers: {} as Handlers,
};

export function countRenders<T extends object>(antd: T, names: (keyof T & string)[]): T {
  const counted = names.map((name) => {
    const Original = antd[name] as ComponentType<object>;
    const Counted = (props: object) => {
      live.renders[name] = (live.renders[name] ?? 0) + 1;
      return <Original {...props} />;
    };
    return [name, Object.assign(Counted, Original)];
  });
  return { ...antd, ...Object.fromEntries(counted) };
}

// The real hook subscribes once, so later handlers never reach the socket either.
export function captureHandlers(handlers: Handlers) {
  for (const [event, handler] of Object.entries(handlers)) live.handlers[event] ??= handler;
}

// React Query notifies its observers on a timer, so a push settles one macrotask later.
export function settle(run: () => void = () => {}) {
  return act(async () => {
    run();
    await new Promise((resolve) => setTimeout(resolve, 5));
  });
}

export function push(event: string, payload: unknown) {
  return settle(() => live.handlers[event](payload));
}
