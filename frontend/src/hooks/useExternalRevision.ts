import { useCallback, useState } from 'react';

const snapshot = (value: unknown) => JSON.stringify([value]);

// For editors that keep their own copy of `value`: the revision grows only when someone else
// changed it, so keying the editor by it reloads the copy without disturbing the user's typing.
export function useExternalRevision(value: unknown) {
  const current = snapshot(value);
  const [state, setState] = useState<{
    seen: string;
    emitted: string | null;
    awaitingEcho: boolean;
    revision: number;
  }>({ seen: current, emitted: null, awaitingEcho: false, revision: 0 });

  if (state.awaitingEcho || current !== state.seen) {
    // The render that follows an emit carries its echo, even one the parent normalized.
    const own = state.awaitingEcho || current === state.emitted;
    setState({
      seen: current,
      emitted: own ? state.emitted : null,
      awaitingEcho: false,
      revision: own ? state.revision : state.revision + 1,
    });
  }

  const noteEmit = useCallback((next: unknown) => {
    setState((prev) => ({ ...prev, emitted: snapshot(next), awaitingEcho: true }));
  }, []);

  return { revision: state.revision, noteEmit };
}
